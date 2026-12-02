package botsource

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/bundle"
)

// docs/cloud-rest-api.md: a store-bound tar.gz stops once it inflates more
// than 256 MiB beyond the files it writes, the skipped entries and every
// header with its long-name records included. 280 node_modules entries with
// names of about 1 MB each inflate past it before Skip reads a name, and are
// refused.
func TestArchiveLimits_ATarGzInflatesAtMost256MiBBeyondWhatItWrites(t *testing.T) {
	if MaxArchiveSkippedBytes != 256<<20 {
		t.Fatalf("MaxArchiveSkippedBytes = %d, the docs say 256 MiB", MaxArchiveSkippedBytes)
	}
	// One gzip member per piece, the long-name entry's compressed once and
	// repeated: gzip.Reader reads concatenated members as one stream.
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	if err := tw.WriteHeader(&tar.Header{Name: MainBotFile, Mode: 0o644, Size: int64(len(miniBot)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, miniBot); err != nil {
		t.Fatal(err)
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	head := gzipMember(t, tarBuf.Bytes())
	tarBuf.Reset()
	const nameLen = 1_000_000
	if err := tw.WriteHeader(&tar.Header{Name: "node_modules/" + strings.Repeat("x", nameLen-len("node_modules/")), Mode: 0o644, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	entry := gzipMember(t, tarBuf.Bytes())
	tarBuf.Reset()
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	archive := append(head, bytes.Repeat(entry, 280)...)
	archive = append(archive, gzipMember(t, tarBuf.Bytes())...)
	_, err := bundle.ExtractArchiveAt(bytes.NewReader(archive), int64(len(archive)), t.TempDir(), ArchiveLimits)
	if err == nil || !strings.Contains(err.Error(), "(MaxSkippedBytes)") {
		t.Fatalf("280 skipped entries of 1 MB names (about 267 MiB inflated) = %v, want the refusal naming MaxSkippedBytes", err)
	}
}

func gzipMember(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gz.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
