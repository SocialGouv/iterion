package bundle

import (
	"archive/zip"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// zipOf builds a ZIP holding each name with the body body(name).
func zipOf(t *testing.T, names []string, body func(name string, w io.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		body(name, w)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// writtenUnder sums the sizes and counts the regular files under dir.
func writtenUnder(t *testing.T, dir string) (bytesOnDisk int64, files int) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, ierr := d.Info()
			if ierr != nil {
				return ierr
			}
			bytesOnDisk += info.Size()
			files++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bytesOnDisk, files
}

func TestExtractArchiveAt_AZipBombLandsNoMoreThanItsByteCap(t *testing.T) {
	const bomb = 250 << 20
	archive := zipOf(t, []string{"main.bot"}, func(_ string, w io.Writer) {
		chunk := make([]byte, 1<<20)
		for i := 0; i < bomb/len(chunk); i++ {
			if _, err := w.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
	})
	if len(archive) > 512<<10 {
		t.Fatalf("the bomb archive is %d bytes, want a small archive", len(archive))
	}
	dest := t.TempDir()
	limits := ExtractLimits{MaxBytes: 6 << 20, MaxFiles: 512, MaxEntries: 2048}
	_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), dest, limits)
	if err == nil || !strings.Contains(err.Error(), "total size exceeds limit (6291456 bytes)") {
		t.Fatalf("a 250 MiB entry under a 6 MiB cap = %v, want the byte cap's refusal", err)
	}
	if n, _ := writtenUnder(t, dest); n > limits.MaxBytes {
		t.Fatalf("the refused extraction left %d bytes on disk, over the %d-byte cap", n, limits.MaxBytes)
	}
}

func TestExtractArchiveAt_EntriesSummingPastTheByteCapStopBeforeTheCap(t *testing.T) {
	archive := zipOf(t, []string{"a.md", "b.md", "c.md"}, func(_ string, w io.Writer) {
		if _, err := w.Write(make([]byte, 4<<20)); err != nil {
			t.Fatal(err)
		}
	})
	dest := t.TempDir()
	limits := ExtractLimits{MaxBytes: 6 << 20, MaxFiles: 512, MaxEntries: 2048}
	_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), dest, limits)
	if err == nil || !strings.Contains(err.Error(), "total size exceeds limit") {
		t.Fatalf("three 4 MiB entries under a 6 MiB cap = %v, want the byte cap's refusal", err)
	}
	if n, _ := writtenUnder(t, dest); n > limits.MaxBytes {
		t.Fatalf("the refused extraction left %d bytes on disk, over the %d-byte cap", n, limits.MaxBytes)
	}
}

func TestExtractArchiveAt_AFileCountPastTheCapIsRefused(t *testing.T) {
	names := []string{"a.md", "b.md", "c.md", "d.md"}
	archive := zipOf(t, names, func(name string, w io.Writer) { _, _ = io.WriteString(w, name) })
	dest := t.TempDir()
	limits := ExtractLimits{MaxBytes: 1 << 20, MaxFiles: 3, MaxEntries: 100}
	_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), dest, limits)
	if err == nil || !strings.Contains(err.Error(), "too many files (>3)") {
		t.Fatalf("4 files under a 3-file cap = %v, want the file cap's refusal", err)
	}
	if _, files := writtenUnder(t, dest); files > 3 {
		t.Fatalf("the refused extraction wrote %d files, over the 3-file cap", files)
	}
}

func TestExtractArchiveAt_APathPastTheBoundsIsRefusedBeforeAnyDirectory(t *testing.T) {
	deep := strings.Repeat("d/", MaxPathSegments) + "x.md"
	long := strings.Repeat("l", MaxPathBytes+1)
	for name, entry := range map[string]string{"deep": deep, "long": long} {
		t.Run(name, func(t *testing.T) {
			archive := zipOf(t, []string{entry}, func(_ string, w io.Writer) { _, _ = io.WriteString(w, "x") })
			dest := t.TempDir()
			_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), dest, DefaultExtractLimits())
			if err == nil || !strings.Contains(err.Error(), "limit (MaxPath") {
				t.Fatalf("entry %.40q… = %v, want the path bound's refusal", entry, err)
			}
			left, rerr := os.ReadDir(dest)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if len(left) != 0 {
				t.Fatalf("the refused entry created %v under the destination", left)
			}
		})
	}
}

func TestCheckPathBounds_AcceptsTheBoundsThemselves(t *testing.T) {
	atDepth := strings.TrimSuffix(strings.Repeat("d/", MaxPathSegments), "/")
	if err := CheckPathBounds(atDepth); err != nil {
		t.Fatalf("a %d-segment path = %v, want accepted", MaxPathSegments, err)
	}
	if err := CheckPathBounds(atDepth + "/"); err != nil {
		t.Fatalf("a directory entry at the bound = %v, want accepted", err)
	}
	if err := CheckPathBounds(strings.Repeat("l", MaxPathBytes)); err != nil {
		t.Fatalf("a %d-byte path = %v, want accepted", MaxPathBytes, err)
	}
}
