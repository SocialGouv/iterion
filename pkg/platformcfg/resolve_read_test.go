package platformcfg

import (
	"context"
	"errors"
	"testing"
	"time"
)

type readProbe struct{ Value int }

// Resolve tells "nothing stored" from "nothing known": a first read that
// failed serves nil with read=false, through the TTL that re-arms on the
// failure as well; a read that answered nothing serves nil with read=true;
// once a read has answered, a later failure serves the last value as read.
// Red when Resolve reports the cache's state instead of the readiness.
func TestResolver_ResolveReportsWhetherTheStoreAnswered(t *testing.T) {
	var fail bool
	var rec *readProbe
	r := NewResolverFunc(func(context.Context) (*readProbe, error) {
		if fail {
			return nil, errors.New("store down")
		}
		return rec, nil
	}, nil)
	clock := time.Unix(0, 0)
	r.now = func() time.Time { return clock }
	ctx := context.Background()

	fail = true
	if v, read := r.Resolve(ctx); v != nil || read {
		t.Fatalf("a failed first read = (%v, %v), want (nil, false)", v, read)
	}
	if v, read := r.Resolve(ctx); v != nil || read {
		t.Fatalf("the failed first read, served from the re-armed TTL = (%v, %v), want (nil, false)", v, read)
	}

	fail = false
	clock = clock.Add(r.ttl)
	if v, read := r.Resolve(ctx); v != nil || !read {
		t.Fatalf("a read that answered nothing = (%v, %v), want (nil, true)", v, read)
	}

	rec = &readProbe{Value: 7}
	r.Invalidate()
	if v, read := r.Resolve(ctx); v == nil || v.Value != 7 || !read {
		t.Fatalf("a read that answered = (%v, %v), want ({7}, true)", v, read)
	}

	fail = true
	clock = clock.Add(r.ttl)
	if v, read := r.Resolve(ctx); v == nil || v.Value != 7 || !read {
		t.Fatalf("a failed read after an answer = (%v, %v), want the last value ({7}, true)", v, read)
	}
	if got := r.Get(ctx); got == nil || got.Value != 7 {
		t.Fatalf("Get = %v, want Resolve's value", got)
	}
}

// A resolver with no store reads nothing, and nothing failed.
func TestResolver_ResolveWithNoStoreIsRead(t *testing.T) {
	var r *Resolver[readProbe]
	if v, read := r.Resolve(context.Background()); v != nil || !read {
		t.Fatalf("nil resolver = (%v, %v), want (nil, true)", v, read)
	}
}
