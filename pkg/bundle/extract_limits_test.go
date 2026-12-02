package bundle

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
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
	if err == nil || !strings.Contains(err.Error(), "add up to more than 6291456 bytes (MaxBytes)") {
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
	if err == nil || !strings.Contains(err.Error(), "(MaxBytes)") {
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
	if err == nil || !strings.Contains(err.Error(), `more than 3 files to write (MaxFiles), at "d.md"`) {
		t.Fatalf("4 files under a 3-file cap = %v, want the file cap's refusal", err)
	}
	if _, files := writtenUnder(t, dest); files > 3 {
		t.Fatalf("the refused extraction wrote %d files, over the 3-file cap", files)
	}
}

// storeBoundLimits are the shape of a store-bound extraction
// (botsource.ArchiveLimits), path bounds set.
var storeBoundLimits = ExtractLimits{MaxBytes: 6 << 20, MaxFiles: 512, MaxEntries: 2048, MaxPathSegments: MaxPathSegments, MaxPathBytes: MaxPathBytes}

func TestExtractArchiveAt_APathPastTheBoundsIsRefusedBeforeAnyDirectory(t *testing.T) {
	deep := strings.Repeat("d/", MaxPathSegments) + "x.md"
	long := strings.Repeat("l", MaxPathBytes+1)
	for name, entry := range map[string]string{"deep": deep, "long": long} {
		t.Run(name, func(t *testing.T) {
			archive := zipOf(t, []string{entry}, func(_ string, w io.Writer) { _, _ = io.WriteString(w, "x") })
			dest := t.TempDir()
			_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), dest, storeBoundLimits)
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

// packedLocalBundle packs a bundle holding main.bot and rel with PackDir.
func packedLocalBundle(t *testing.T, rel string) string {
	t.Helper()
	src := t.TempDir()
	for p, c := range map[string]string{"main.bot": "workflow main:\n  entry: done\n", rel: "x\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "b.botz")
	if _, err := PackDir(src, out); err != nil {
		t.Fatalf("PackDir: %v", err)
	}
	return out
}

// The store's path bounds are a field of the extraction: a local bundle
// `iterion pack` writes — a 17-segment vendored path, a 591-byte path —
// opens and extracts under the default limits, and the same archive is
// refused where the bounds are set (a store-bound extraction).
func TestExtractArchiveAt_ThePathBoundsBindOnlyWhereTheyAreSet(t *testing.T) {
	for name, tc := range map[string]struct{ rel, refusal string }{
		"17 segments": {"vendor/" + strings.Repeat("d/", 15) + "x.txt", "(MaxPathSegments)"},
		"591 bytes":   {"data/" + strings.Repeat("l", 240) + "/" + strings.Repeat("m", 240) + "/" + strings.Repeat("n", 100) + ".txt", "(MaxPathBytes)"},
	} {
		t.Run(name, func(t *testing.T) {
			botz := packedLocalBundle(t, tc.rel)
			if _, _, err := Open(botz, t.TempDir()); err != nil {
				t.Errorf("Open of a packed local bundle = %v, want it opened", err)
			}
			data, err := os.ReadFile(botz)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ExtractArchive(bytes.NewReader(data), t.TempDir()); err != nil {
				t.Errorf("ExtractArchive of a packed local bundle = %v, want it extracted", err)
			}
			_, err = ExtractArchiveAt(bytes.NewReader(data), int64(len(data)), t.TempDir(), storeBoundLimits)
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("a store-bound extraction = %v, want the refusal naming %s", err, tc.refusal)
			}
		})
	}
}

// The entries Skip leaves out are neither written nor counted: a tree of
// more entries than every cap extracts, and the path bounds do not reach it.
func TestExtractArchiveAt_SkippedEntriesAreNeitherWrittenNorCounted(t *testing.T) {
	names := []string{"main.bot", "node_modules/" + strings.Repeat("d/", MaxPathSegments) + "deep.js"}
	for i := 0; i < 20; i++ {
		names = append(names, "node_modules/p"+strings.Repeat("x", i)+"/index.js")
	}
	archive := zipOf(t, names, func(name string, w io.Writer) { _, _ = io.WriteString(w, name) })
	limits := storeBoundLimits
	limits.MaxFiles, limits.MaxEntries = 2, 2
	limits.Skip = func(name string) bool { return strings.HasPrefix(name, "node_modules/") }
	dest := t.TempDir()
	n, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), dest, limits)
	if err != nil || n != 1 {
		t.Fatalf("an archive whose extra entries Skip leaves out = %d files, %v; want main.bot alone", n, err)
	}
	if _, files := writtenUnder(t, dest); files != 1 {
		t.Fatalf("%d files written, want main.bot alone", files)
	}
}

// tarGzOf builds a tar.gz holding each name with a body of sizes[name]
// zero bytes.
func tarGzOf(t *testing.T, names []string, sizes map[string]int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: sizes[name], Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(tw, zeroReader{}, sizes[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// A tar.gz reads past the body of every entry it leaves out: under
// MaxSkippedBytes a draft or a skipped tree inflating past it stops the
// extraction, naming the cap; with the field zero it extracts.
func TestExtractArchiveAt_ATarGzReadsPastSkippedBodiesWithinMaxSkippedBytes(t *testing.T) {
	archive := tarGzOf(t, []string{"main.bot", "notes.bot.yaml", "node_modules/big.js"}, map[string]int64{"main.bot": 5, "notes.bot.yaml": 3 << 20, "node_modules/big.js": 3 << 20})
	limits := storeBoundLimits
	limits.Skip = func(name string) bool { return strings.HasPrefix(name, "node_modules/") }
	if _, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), t.TempDir(), limits); err != nil {
		t.Fatalf("no MaxSkippedBytes = %v, want extracted", err)
	}
	for name, budget := range map[string]int64{"the draft": 1 << 20, "the skipped tree": 5 << 20} {
		limits.MaxSkippedBytes = budget
		_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), t.TempDir(), limits)
		if err == nil || !strings.Contains(err.Error(), "(MaxSkippedBytes)") {
			t.Errorf("%s past a %d-byte MaxSkippedBytes = %v, want the refusal naming MaxSkippedBytes", name, budget, err)
		}
	}
}

// longNameTarGz builds a tar.gz holding main.bot and n entries under
// node_modules/ whose names run nameLen bytes: archive/tar carries each in a
// PAX record the reader inflates before Skip sees the name.
func longNameTarGz(t *testing.T, n, nameLen int) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "main.bot", Mode: 0o644, Size: 5, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, "main\n"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("node_modules/%03d", i) + strings.Repeat("x", nameLen-len("node_modules/000"))
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Long names inflate before Skip reads them: the bytes the stream yields,
// not a header block per entry, are charged to MaxSkippedBytes.
func TestExtractArchiveAt_LongSkippedNamesAreChargedWhatTheyInflate(t *testing.T) {
	archive := longNameTarGz(t, 24, 512<<10) // 24 names of 512 KiB: 12 MiB inflated
	limits := storeBoundLimits
	limits.Skip = func(name string) bool { return strings.HasPrefix(name, "node_modules/") }
	limits.MaxSkippedBytes = 8 << 20
	_, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), t.TempDir(), limits)
	if err == nil || !strings.Contains(err.Error(), "(MaxSkippedBytes)") {
		t.Fatalf("24 skipped 512 KiB names past an 8 MiB MaxSkippedBytes = %v, want the refusal naming MaxSkippedBytes", err)
	}
	limits.MaxSkippedBytes = 16 << 20
	if n, err := ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), t.TempDir(), limits); err != nil || n != 1 {
		t.Fatalf("the same archive under a 16 MiB MaxSkippedBytes = %d files, %v; want main.bot extracted", n, err)
	}
}

// The headers of the entries written are inflated too: a PAX record a
// written file carries is charged to MaxSkippedBytes as it inflates.
func TestExtractArchiveAt_PAXRecordsOfWrittenFilesAreCharged(t *testing.T) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	for i := 0; i < 12; i++ {
		hdr := &tar.Header{Name: fmt.Sprintf("f%02d.md", i), Mode: 0o644, Size: 1, Typeflag: tar.TypeReg, Format: tar.FormatPAX,
			PAXRecords: map[string]string{"comment": strings.Repeat("c", 900<<10)}}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	limits := storeBoundLimits
	limits.MaxSkippedBytes = 8 << 20
	_, err = ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), t.TempDir(), limits)
	if err == nil || !strings.Contains(err.Error(), "(MaxSkippedBytes)") {
		t.Fatalf("12 written files carrying 900 KiB PAX records past an 8 MiB MaxSkippedBytes = %v, want the refusal naming MaxSkippedBytes", err)
	}
}

// A metered stream yields up to its limit and refuses the rest: a tar.gz
// extraction under MaxSkippedBytes never inflates past MaxBytes +
// MaxSkippedBytes.
func TestMeteredReaderYieldsNothingPastItsLimit(t *testing.T) {
	m := &meteredReader{r: strings.NewReader(strings.Repeat("z", 10)), limit: 4}
	got, err := io.ReadAll(m)
	if len(got) != 4 || !errors.Is(err, errStreamPastLimit) {
		t.Fatalf("ReadAll = %d bytes, %v; want 4 bytes then errStreamPastLimit", len(got), err)
	}
}
