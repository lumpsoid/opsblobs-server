package store

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ImportSummary reports what an Import actually landed, so an operator gets
// immediate confirmation the import matches what was exported (spec P13).
type ImportSummary struct {
	Manifest     Manifest
	VaultCount   int
	OpCount      int
	BlobCount    int
	BlobRowCount int
}

// ErrDataDirNotEmpty is returned by Import when dbPath or blobDir already
// hold data and force is false.
var ErrDataDirNotEmpty = errors.New("data directory is not empty (use -force to overwrite)")

// ErrManifestSchemaMismatch is returned by Import when the archive's manifest
// schema_version doesn't match the version this binary understands.
var ErrManifestSchemaMismatch = errors.New("export archive schema_version is not supported by this server version")

// Import extracts an export archive (see Export) into dbPath/blobDir. It
// targets a fresh instance only (spec P13, "Decision needed": v1 does not
// support merging into an already-populated instance): unless force is true,
// it refuses to run if dbPath already exists with any content or blobDir
// already contains any file, touching nothing in that case. The archive is
// extracted to a temporary directory and validated (manifest schema check +
// PRAGMA integrity_check) before anything is moved into place, so a bad
// archive never leaves a half-imported instance behind.
func Import(ctx context.Context, archivePath, dbPath, blobDir string, force bool) (ImportSummary, error) {
	if !force {
		nonEmpty, err := dataDirNonEmpty(dbPath, blobDir)
		if err != nil {
			return ImportSummary{}, err
		}
		if nonEmpty {
			return ImportSummary{}, ErrDataDirNotEmpty
		}
	}

	tmpDir, err := os.MkdirTemp("", "vault-sync-import-*")
	if err != nil {
		return ImportSummary{}, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	manifest, tmpDBPath, tmpBlobDir, err := extractArchive(archivePath, tmpDir)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("extract archive: %w", err)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return ImportSummary{}, fmt.Errorf("%w: archive has schema_version %d, this server supports %d",
			ErrManifestSchemaMismatch, manifest.SchemaVersion, ManifestSchemaVersion)
	}
	if err := checkDBIntegrity(tmpDBPath); err != nil {
		return ImportSummary{}, fmt.Errorf("imported database failed integrity check: %w", err)
	}

	if dir := filepath.Dir(dbPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ImportSummary{}, fmt.Errorf("create data dir: %w", err)
		}
	}
	if err := moveFile(tmpDBPath, dbPath); err != nil {
		return ImportSummary{}, fmt.Errorf("install database: %w", err)
	}
	if err := moveBlobTree(tmpBlobDir, blobDir); err != nil {
		return ImportSummary{}, fmt.Errorf("install blobs: %w", err)
	}

	st, err := Open(dbPath, blobDir)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("open imported store: %w", err)
	}
	defer st.Close()

	summary := ImportSummary{Manifest: manifest}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vaults").Scan(&summary.VaultCount); err != nil {
		return ImportSummary{}, fmt.Errorf("count vaults: %w", err)
	}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ops").Scan(&summary.OpCount); err != nil {
		return ImportSummary{}, fmt.Errorf("count ops: %w", err)
	}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM blobs").Scan(&summary.BlobRowCount); err != nil {
		return ImportSummary{}, fmt.Errorf("count blob rows: %w", err)
	}
	blobFileCount, err := countFiles(blobDir)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("count blob files: %w", err)
	}
	summary.BlobCount = blobFileCount
	return summary, nil
}

// dataDirNonEmpty reports whether dbPath already holds a non-empty database
// file or blobDir already contains any blob file.
func dataDirNonEmpty(dbPath, blobDir string) (bool, error) {
	if fi, err := os.Stat(dbPath); err == nil {
		if fi.Size() > 0 {
			return true, nil
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	n, err := countFiles(blobDir)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// countFiles counts regular files under root, or 0 if root does not exist.
func countFiles(root string) (int, error) {
	n := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && path == root {
				return filepath.SkipDir
			}
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return n, err
}

// extractArchive extracts an export archive's manifest, database file, and
// blob tree into tmpDir, returning the parsed manifest and the extracted
// database/blob-tree paths. Entry names are validated to stay within tmpDir
// (no path traversal via "..").
func extractArchive(archivePath, tmpDir string) (manifest Manifest, dbPath, blobDir string, err error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, "", "", err
	}
	defer f.Close()

	dbPath = filepath.Join(tmpDir, "vault-sync.db")
	blobDir = filepath.Join(tmpDir, "blobs")
	haveManifest := false

	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, "", "", err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		switch {
		case hdr.Name == "manifest.json":
			data, err := io.ReadAll(tr)
			if err != nil {
				return Manifest{}, "", "", err
			}
			if err := json.Unmarshal(data, &manifest); err != nil {
				return Manifest{}, "", "", fmt.Errorf("parse manifest.json: %w", err)
			}
			haveManifest = true
		case hdr.Name == "vault-sync.db":
			if err := extractFile(tr, dbPath); err != nil {
				return Manifest{}, "", "", err
			}
		case strings.HasPrefix(hdr.Name, "blobs/"):
			rel := strings.TrimPrefix(hdr.Name, "blobs/")
			dest, err := safeJoin(blobDir, rel)
			if err != nil {
				return Manifest{}, "", "", err
			}
			if err := extractFile(tr, dest); err != nil {
				return Manifest{}, "", "", err
			}
		default:
			return Manifest{}, "", "", fmt.Errorf("unexpected archive entry %q", hdr.Name)
		}
	}
	if !haveManifest {
		return Manifest{}, "", "", errors.New("archive is missing manifest.json")
	}
	return manifest, dbPath, blobDir, nil
}

// safeJoin joins rel onto root, refusing any path that would escape root
// (a zip-slip guard against a maliciously crafted archive).
func safeJoin(root, rel string) (string, error) {
	dest := filepath.Join(root, rel)
	if dest != root && !strings.HasPrefix(dest, root+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q escapes its directory", rel)
	}
	return dest, nil
}

// extractFile writes r's remaining bytes to dest, creating parent dirs.
func extractFile(r io.Reader, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, r); err != nil {
		return err
	}
	return out.Close()
}

// checkDBIntegrity opens the SQLite file at path read-only and runs
// PRAGMA integrity_check, returning an error unless it reports "ok".
func checkDBIntegrity(path string) error {
	dsn := fmt.Sprintf("file:%s?mode=ro", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("integrity_check: %s", result)
	}
	return nil
}

// moveFile relocates src to dst, falling back to copy+remove when a plain
// rename fails (e.g. src and dst are on different filesystems).
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	in.Close()
	return os.Remove(src)
}

// moveBlobTree relocates every file under srcRoot to the same relative path
// under dstRoot, creating directories as needed.
func moveBlobTree(srcRoot, dstRoot string) error {
	if _, err := os.Stat(srcRoot); os.IsNotExist(err) {
		return os.MkdirAll(dstRoot, 0o755)
	}
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(dstRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		return moveFile(path, dest)
	})
}
