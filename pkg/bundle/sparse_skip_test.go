package bundle

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A GNU-sparse entry declares a logical size made of holes, with no physical
// bytes. An entry the extraction leaves out (a skipped tree, a draft) is never
// read, so its holes are never expanded: the archive is judged on the bytes
// its stream really yields, at once.

func sparseUstarBlock(name string, typeflag byte, size int64) []byte {
	b := make([]byte, 512)
	copy(b[0:100], name)
	copy(b[100:108], "0000644\x00")
	copy(b[108:116], "0000000\x00")
	copy(b[116:124], "0000000\x00")
	copy(b[124:136], fmt.Sprintf("%011o\x00", size))
	copy(b[136:148], fmt.Sprintf("%011o\x00", 0))
	b[156] = typeflag
	copy(b[257:263], "ustar\x00")
	copy(b[263:265], "00")
	for i := 148; i < 156; i++ {
		b[i] = ' '
	}
	var sum int64
	for _, c := range b {
		sum += int64(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

func sparsePad(b []byte) []byte {
	if r := len(b) % 512; r != 0 {
		b = append(b, make([]byte, 512-r)...)
	}
	return b
}

func sparsePaxRecord(k, v string) string {
	body := " " + k + "=" + v + "\n"
	n := len(body)
	for {
		s := strconv.Itoa(n) + body
		if len(s) == n {
			return s
		}
		n = len(s)
	}
}

// sparseEntry is a PAX GNU-sparse 0.1 entry of logical size `logical` that
// holds no data.
func sparseEntry(name string, logical int64) []byte {
	recs := sparsePaxRecord("GNU.sparse.major", "0") + sparsePaxRecord("GNU.sparse.minor", "1") +
		sparsePaxRecord("GNU.sparse.numblocks", "0") + sparsePaxRecord("GNU.sparse.size", strconv.FormatInt(logical, 10))
	out := sparseUstarBlock("PaxHeaders/x", 'x', int64(len(recs)))
	out = append(out, sparsePad([]byte(recs))...)
	return append(out, sparseUstarBlock(name, '0', 0)...)
}

func sparseTarGz(t *testing.T, entries ...[]byte) []byte {
	t.Helper()
	var raw []byte
	for _, e := range entries {
		raw = append(raw, e...)
	}
	raw = append(raw, make([]byte, 1024)...)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractArchiveAt_ASparseEntryLeftOutIsNeverExpanded(t *testing.T) {
	limits := ExtractLimits{
		MaxBytes:        6 << 20,
		MaxFiles:        512,
		MaxEntries:      2048,
		MaxSkippedBytes: 256 << 20,
		Skip:            func(name string) bool { return strings.HasPrefix(name, "node_modules/") },
	}
	main := "workflow x {}\n"
	for _, tc := range []struct{ what, name string }{
		{"a skipped tree", "node_modules/pkg/huge.bin"},
		{"a draft", "huge.bot.yaml"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			regular := append(sparseUstarBlock("main.bot", '0', int64(len(main))), sparsePad([]byte(main))...)
			gz := sparseTarGz(t, regular, sparseEntry(tc.name, 1<<62))
			done := make(chan error, 1)
			go func() {
				_, err := ExtractArchiveAt(bytes.NewReader(gz), int64(len(gz)), filepath.Join(t.TempDir(), "x"), limits)
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("ExtractArchiveAt = %v, want the archive accepted: the left-out entry inflates nothing", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("ExtractArchiveAt still running after 10s on a %d-byte archive: the left-out sparse entry's holes are being expanded", len(gz))
			}
		})
	}
}
