package store

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// BenchmarkBlobDownload contrasts the two blob-read mechanisms behind GET
// /blobs/{hash}: the pre-change whole-file read (ReadBlob -> os.ReadFile, which
// the handler then wrote to the socket) versus the current streaming read
// (OpenBlob + io.Copy). Run it with -benchmem; the point is the allocs/op and
// B/op columns, not wall time (the OS page cache serves both). The buffered
// variant allocates ~blob-size on every request, so K concurrent large-blob
// downloads pin K x blob-size of heap; the streaming variant allocates a fixed
// ~32 KB io.Copy buffer regardless of blob size.
//
//	go test ./internal/store/ -run '^$' -bench BenchmarkBlobDownload -benchmem
func BenchmarkBlobDownload(b *testing.B) {
	st, ctx, vaultID := newVault(b)
	for _, size := range []int{1 << 20, 16 << 20} { // 1 MiB, 16 MiB
		h := hashN(b, size)
		if _, err := st.WriteBlobs(ctx, vaultID, []domain.BlobInput{{Hash: h, Data: bytes.Repeat([]byte("x"), size)}}); err != nil {
			b.Fatal(err)
		}

		b.Run(fmt.Sprintf("buffered/%dMiB", size>>20), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				data, err := st.ReadBlob(ctx, vaultID, h)
				if err != nil {
					b.Fatal(err)
				}
				sink = len(data) // keep the read from being optimised away
			}
		})

		b.Run(fmt.Sprintf("streaming/%dMiB", size>>20), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				rc, _, err := st.OpenBlob(ctx, vaultID, h)
				if err != nil {
					b.Fatal(err)
				}
				n, err := io.Copy(io.Discard, rc)
				rc.Close()
				if err != nil {
					b.Fatal(err)
				}
				sink = int(n)
			}
		})
	}
}

// sink defeats dead-code elimination of the benchmarked reads.
var sink int

// BenchmarkWriteBlobsFanout measures a batch blob write at varying worker counts.
// writeBlobFilesParallel keys its fan-out off GOMAXPROCS, so procs=1 is the old
// serial path and procs>1 is the parallel one — the sub-benchmarks show whether
// spreading the file writes actually buys wall-clock throughput on the underlying
// storage (SetBytes reports it as MB/s).
//
// By default it writes into b.TempDir(); on many systems /tmp is tmpfs
// (memory-backed), where parallel writes see no I/O wait and the fan-out won't
// help — a real result needs real storage. Point SYNC_BENCH_DIR at a path on the
// target disk to measure that:
//
//	SYNC_BENCH_DIR=/var/lib/vault-sync go test ./internal/store/ \
//	    -run '^$' -bench BenchmarkWriteBlobsFanout
func BenchmarkWriteBlobsFanout(b *testing.B) {
	const (
		nBlobs   = 256      // == MaxBlobsPerBatch default
		blobSize = 16 << 10 // 16 KiB, representative of a batched (small) blob
	)
	for _, procs := range []int{1, 2, 4, 8} {
		b.Run(fmt.Sprintf("procs=%d", procs), func(b *testing.B) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))

			st, ctx, vaultID := newVaultAt(b, benchDir(b))
			blobs := make([]domain.BlobInput, nBlobs)
			for j := range blobs {
				blobs[j] = domain.BlobInput{Hash: hashN(b, j+1), Data: make([]byte, blobSize)}
			}

			b.SetBytes(int64(nBlobs * blobSize))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.WriteBlobs(ctx, vaultID, blobs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// benchDir returns the directory to build the store in. With SYNC_BENCH_DIR set,
// it makes a fresh, auto-removed subdir there (so a benchmark hits real storage);
// otherwise it falls back to the framework temp dir.
func benchDir(tb testing.TB) string {
	base := os.Getenv("SYNC_BENCH_DIR")
	if base == "" {
		return tb.TempDir()
	}
	dir, err := os.MkdirTemp(base, "sync-bench-*")
	if err != nil {
		tb.Fatalf("mkdir bench dir under %s: %v", base, err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
