package store

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ManifestSchemaVersion is the current export archive manifest schema. Import
// refuses an archive whose manifest carries a different version, so a future
// incompatible archive layout fails loudly instead of silently corrupting data.
const ManifestSchemaVersion = 1

// Manifest describes an export archive's contents (spec P13): enough for
// Import to sanity-check compatibility and for an operator to eyeball what
// they're holding without extracting anything.
type Manifest struct {
	SchemaVersion int    `json:"schema_version"`
	ServerVersion string `json:"server_version"`
	ExportedAt    string `json:"exported_at"`
	BlobCount     int    `json:"blob_count"`
}

// Export writes a single portable tar archive containing a consistent
// snapshot of the database (via Backup/VACUUM INTO) plus every blob file
// under the vault directory, alongside a manifest.json. Unlike Backup (which
// only covers the database, for same-box disaster recovery), Export bundles
// everything needed to stand up a whole new instance from one file (spec
// P13). No compression is applied: blobs are encrypted ciphertext and don't
// compress meaningfully.
func (s *Store) Export(ctx context.Context, outPath, serverVersion string) error {
	tmpDir, err := os.MkdirTemp("", "vault-sync-export-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tmpDBPath := filepath.Join(tmpDir, "vault-sync.db")
	if err := s.Backup(ctx, tmpDBPath); err != nil {
		return fmt.Errorf("snapshot database: %w", err)
	}

	// Walk the blob directory first to get an accurate blob_count for the
	// manifest before any bytes are written to the archive.
	type blobFile struct{ absPath, archiveName string }
	var blobFiles []blobFile
	if err := filepath.WalkDir(s.blobDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(s.blobDir, path)
		if err != nil {
			return err
		}
		blobFiles = append(blobFiles, blobFile{absPath: path, archiveName: filepath.ToSlash(filepath.Join("blobs", rel))})
		return nil
	}); err != nil {
		return fmt.Errorf("walk blob dir: %w", err)
	}

	manifest := Manifest{
		SchemaVersion: ManifestSchemaVersion,
		ServerVersion: serverVersion,
		ExportedAt:    time.Now().UTC().Format(time.RFC3339),
		BlobCount:     len(blobFiles),
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}

	out, err := os.Create(outPath)
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	defer out.Close()

	tw := tar.NewWriter(out)
	if err := addBytesToTar(tw, manifestBytes, "manifest.json"); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := addFileToTar(tw, tmpDBPath, "vault-sync.db"); err != nil {
		return fmt.Errorf("write database: %w", err)
	}
	for _, bf := range blobFiles {
		if err := addFileToTar(tw, bf.absPath, bf.archiveName); err != nil {
			return fmt.Errorf("write blob %s: %w", bf.archiveName, err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("finalize archive: %w", err)
	}
	return out.Close()
}

// addFileToTar streams path's contents into the archive under archiveName.
func addFileToTar(tw *tar.Writer, path, archiveName string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: archiveName, Mode: 0o644, Size: fi.Size()}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// addBytesToTar writes an in-memory blob (the manifest) into the archive
// under archiveName.
func addBytesToTar(tw *tar.Writer, data []byte, archiveName string) error {
	if err := tw.WriteHeader(&tar.Header{Name: archiveName, Mode: 0o644, Size: int64(len(data))}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}
