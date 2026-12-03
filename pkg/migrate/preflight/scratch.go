package preflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/store"
)

// gzipMagic opens every gzip stream (RFC 1952).
var gzipMagic = [2]byte{0x1f, 0x8b}

// scratchBanks counts the gzip-encoded payloads a run store keeps: the
// scratch banks of parked runs (ADR-106), one gzip'd tar per run.
type scratchBanks struct{}

func (scratchBanks) ID() string   { return "scratch-banks" }
func (scratchBanks) Version() int { return 1 }
func (scratchBanks) Summary() string {
	return "gzip-encoded payloads: the scratch banks of parked runs, one gzip'd tar per run, by the status of the run holding it"
}

func (i scratchBanks) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	switch src.Backend {
	case migrate.BackendMongo:
		return notApplicable("the cloud keeps scratch banks in the bucket (sessions/<run>/scratch.tgz), which the census does not reach: list them from the bucket copy"), nil
	case migrate.BackendFS:
	default:
		return migrate.ItemCensus{}, fmt.Errorf("unknown store backend %q", src.Backend)
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{"not-gzip": 0}}
	var unread int64
	err := walkFSRuns(ctx, src.FS, func(d fsRunDir) error {
		if d.deleted {
			return nil
		}
		if d.doc != nil && d.doc.incarnation {
			fp.Add(d.id, "incarnation-unread")
			unread++
			return nil
		}
		size, gz, ok, err := readBankHeader(src.FS, path.Join(store.FSRunsDir, d.id, store.FSScratchBank))
		if err != nil {
			return fmt.Errorf("run %s: %w", d.id, err)
		}
		if !ok {
			return nil
		}
		key := "no-document"
		if d.doc != nil {
			key = statusKey(d.doc.status)
		}
		fp.Add(d.id, key, strconv.FormatInt(size, 10), strconv.FormatBool(gz))
		c.Count++
		c.Breakdown[key]++
		if !gz {
			c.Breakdown["not-gzip"]++
		}
		c.Refs = append(c.Refs, d.id)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	if unread > 0 {
		c.Breakdown["incarnation-unread"] = unread
		c.Notes = append(c.Notes, fmt.Sprintf("%d runs keep their data outside their run directory (the incarnation protocol): their banks are not counted", unread))
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}

// readBankHeader reports a bank's size and whether it opens as a gzip
// stream; ok is false when the run holds no bank.
func readBankHeader(fsys fs.FS, name string) (size int64, gz, ok bool, err error) {
	f, err := fsys.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, fmt.Errorf("open its scratch bank: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, false, false, fmt.Errorf("stat its scratch bank: %w", err)
	}
	var head [2]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0, false, false, fmt.Errorf("read its scratch bank: %w", err)
	}
	return info.Size(), n == len(head) && head == gzipMagic, true, nil
}
