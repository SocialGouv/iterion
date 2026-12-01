package server

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	webpushgo "github.com/SherClockHolmes/webpush-go"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/usernotify"
	"github.com/SocialGouv/iterion/pkg/usernotify/webpush"
)

const pushKeys = `"keys":{"p256dh":"p","auth":"a"}`

// A push subscription is a URL the server will POST to. On a cloud server it
// is refused unless it is https to a host the SSRF guard accepts: a plain
// http URL, credentials in the URL, a literal loopback, private, link-local or
// metadata address. Nothing refused is stored. Red when the endpoint is
// stored as given.
func TestPushSubscribeRefusesAnEndpointTheServerMustNotReach(t *testing.T) {
	s := newNotifTestServer(t)
	s.cfg.Mode = "cloud"
	ctx := notifCtx("u1", "t1")
	for _, endpoint := range []string{
		"http://fcm.googleapis.com/fcm/send/x",
		"https://user:pass@fcm.googleapis.com/fcm/send/x",
		"https://127.0.0.1/x",
		"https://169.254.169.254/latest/meta-data/",
		"https://[::1]/x",
		"https://10.0.0.7/x",
		"ftp://fcm.googleapis.com/x",
		"https://\uff11\uff12\uff17.\uff10.\uff10.\uff11/x", // fullwidth digits, mapped to 127.0.0.1 when dialed
		"https://[::1%25lo.x]/x",                            // a zoned address
		"https://fcm.googleapis.com/fcm/send/" + strings.Repeat("a", maxPushEndpointBytes),
	} {
		w := httptest.NewRecorder()
		s.handlePushSubscribe(w, notifReq(ctx, "POST", "/api/v1/notifications/push/subscriptions",
			fmt.Sprintf(`{"endpoint":%q,%s}`, endpoint, pushKeys)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d body=%s, want 400", endpoint, w.Code, w.Body.String())
		}
	}
	if subs, _ := s.cfg.PushSubscriptions.ListForUsers(ctx, []string{"u1"}); len(subs) != 0 {
		t.Fatalf("refused endpoints were stored: %+v", subs)
	}
	w := httptest.NewRecorder()
	s.handlePushSubscribe(w, notifReq(ctx, "POST", "/api/v1/notifications/push/subscriptions",
		`{"endpoint":"https://fcm.googleapis.com/fcm/send/abc",`+pushKeys+`}`))
	if w.Code != http.StatusOK {
		t.Fatalf("a push service endpoint: code=%d body=%s, want 200", w.Code, w.Body.String())
	}
}

// One account registers at most WebPushMaxSubscriptions endpoints: a new one
// past the bound is refused, the same endpoint registered again is not, and
// another account has its own bound. 0 removes the bound. Red when the bound
// is not counted, or counts a refresh as a new subscription.
func TestPushSubscribeBoundsTheAccountsSubscriptions(t *testing.T) {
	subscribe := func(s *Server, user, endpoint string) int {
		w := httptest.NewRecorder()
		s.handlePushSubscribe(w, notifReq(notifCtx(user, "t1"), "POST", "/api/v1/notifications/push/subscriptions",
			fmt.Sprintf(`{"endpoint":%q,%s}`, endpoint, pushKeys)))
		return w.Code
	}
	s := newNotifTestServer(t)
	s.cfg.WebPushMaxSubscriptions = 2
	for i, endpoint := range []string{"https://fcm.googleapis.com/fcm/send/a", "https://fcm.googleapis.com/fcm/send/b"} {
		if code := subscribe(s, "u1", endpoint); code != http.StatusOK {
			t.Fatalf("subscription %d: code=%d", i+1, code)
		}
	}
	if code := subscribe(s, "u1", "https://fcm.googleapis.com/fcm/send/c"); code != http.StatusConflict {
		t.Fatalf("a third endpoint past the bound of 2: code=%d, want 409", code)
	}
	if code := subscribe(s, "u1", "https://fcm.googleapis.com/fcm/send/a"); code != http.StatusOK {
		t.Fatalf("an endpoint registered again: code=%d, want 200", code)
	}
	if code := subscribe(s, "u2", "https://fcm.googleapis.com/fcm/send/z"); code != http.StatusOK {
		t.Fatalf("another account: code=%d, want 200", code)
	}
	s.cfg.WebPushMaxSubscriptions = 0
	if code := subscribe(s, "u1", "https://fcm.googleapis.com/fcm/send/c"); code != http.StatusOK {
		t.Fatalf("no bound (0): code=%d, want 200", code)
	}
}

// Registering and the test push are rate-limited on the routes the server
// registers, per account: a burst past each bucket answers 429 even from a new
// client address every time, and another account keeps its own bucket. Red
// when a route loses its limiter or its account tier.
func TestPushRoutesAreRateLimitedPerAccount(t *testing.T) {
	s := newNotifTestServer(t)
	s.cfg.DisableAuth = true
	s.cfg.WebPushMaxSubscriptions = 0
	s.pushSink = webpush.NewSink(webpush.NewMemSubscriptionStore(), s.pushSinkOptions(), nil)
	s.registerNotificationRoutes()
	serve := func(n int, path func(int) string, body func(int) string) []int {
		codes := make([]int, 0, n)
		for i := 0; i < n; i++ {
			var b io.Reader
			if body != nil {
				b = strings.NewReader(body(i))
			}
			r := httptest.NewRequest("POST", path(i), b)
			r.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", i+1)
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, r)
			codes = append(codes, w.Code)
		}
		return codes
	}
	test := serve(5, func(int) string { return "/api/v1/notifications/push/test" }, nil)
	if test[3] != http.StatusTooManyRequests || test[4] != http.StatusTooManyRequests {
		t.Errorf("/push/test codes = %v, want a burst of %v then 429", test, pushTestBucket.burst)
	}
	sub := serve(12, func(int) string { return "/api/v1/notifications/push/subscriptions" }, func(i int) string {
		return fmt.Sprintf(`{"endpoint":"https://fcm.googleapis.com/fcm/send/r%d",%s}`, i, pushKeys)
	})
	if sub[10] != http.StatusTooManyRequests || sub[11] != http.StatusTooManyRequests {
		t.Errorf("/push/subscriptions codes = %v, want a burst of %v then 429", sub, pushSubscribeBucket.burst)
	}
}

// staleFirstList answers the first ListForUsers one subscription short, the
// count a concurrent registration (or another replica) saw before this one's
// write.
type staleFirstList struct {
	webpush.SubscriptionStore
	calls int
}

func (s *staleFirstList) ListForUsers(ctx context.Context, users []string) ([]*webpush.Subscription, error) {
	subs, err := s.SubscriptionStore.ListForUsers(ctx, users)
	s.calls++
	if s.calls == 1 && len(subs) > 0 {
		subs = subs[1:]
	}
	return subs, err
}

// The bound holds on what was stored, not only on the count before the
// write: a registration whose count raced past the bound is taken back after
// its write and answers 409. Red when the bound is checked only before the
// write.
func TestPushSubscribeTakesBackARegistrationThatRacedPastTheBound(t *testing.T) {
	s := newNotifTestServer(t)
	store := &staleFirstList{SubscriptionStore: s.cfg.PushSubscriptions}
	s.cfg.PushSubscriptions = store
	s.cfg.WebPushMaxSubscriptions = 2
	ctx := notifCtx("u1", "t1")
	for _, e := range []string{"a", "b"} {
		if err := store.Upsert(ctx, &webpush.Subscription{UserID: "u1", Endpoint: "https://fcm.googleapis.com/fcm/send/" + e, P256dh: "p", Auth: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	s.handlePushSubscribe(w, notifReq(ctx, "POST", "/api/v1/notifications/push/subscriptions",
		`{"endpoint":"https://fcm.googleapis.com/fcm/send/c",`+pushKeys+`}`))
	subs, _ := store.SubscriptionStore.ListForUsers(ctx, []string{"u1"})
	if w.Code != http.StatusConflict || len(subs) != 2 {
		t.Fatalf("code=%d, %d stored; want 409 and the bound of 2 kept", w.Code, len(subs))
	}
}

// An endpoint of exactly 4096 bytes registers; one byte more is refused. The
// sizes are written out, not read from the constant. Red when the bound moves.
func TestPushSubscribeEndpointSizeBoundIsExact(t *testing.T) {
	s := newNotifTestServer(t)
	prefix := "https://fcm.googleapis.com/fcm/send/"
	for _, c := range []struct {
		n    int
		want int
	}{{4096, http.StatusOK}, {4097, http.StatusBadRequest}} {
		endpoint := prefix + strings.Repeat("a", c.n-len(prefix))
		w := httptest.NewRecorder()
		s.handlePushSubscribe(w, notifReq(notifCtx("u1", "t1"), "POST", "/api/v1/notifications/push/subscriptions",
			fmt.Sprintf(`{"endpoint":%q,%s}`, endpoint, pushKeys)))
		if w.Code != c.want {
			t.Errorf("a %d-byte endpoint: code=%d, want %d", c.n, w.Code, c.want)
		}
	}
}

// Refreshing a known endpoint is never taken back, even on an account already
// over the bound (rows from before it, or a bound the operator lowered): the
// browser keeps its subscription and must keep receiving. Red when the
// take-back after the write also judges a refresh.
func TestPushSubscribeKeepsARefreshOnAnAccountOverTheBound(t *testing.T) {
	s := newNotifTestServer(t)
	s.cfg.WebPushMaxSubscriptions = 2
	ctx := notifCtx("u1", "t1")
	for _, e := range []string{"a", "b", "c"} {
		if err := s.cfg.PushSubscriptions.Upsert(ctx, &webpush.Subscription{UserID: "u1", Endpoint: "https://fcm.googleapis.com/fcm/send/" + e, P256dh: "p", Auth: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	s.handlePushSubscribe(w, notifReq(ctx, "POST", "/api/v1/notifications/push/subscriptions",
		`{"endpoint":"https://fcm.googleapis.com/fcm/send/c",`+pushKeys+`}`))
	subs, _ := s.cfg.PushSubscriptions.ListForUsers(ctx, []string{"u1"})
	kept := false
	for _, x := range subs {
		kept = kept || x.Endpoint == "https://fcm.googleapis.com/fcm/send/c"
	}
	if w.Code != http.StatusOK || !kept {
		t.Fatalf("refresh of a known endpoint over the bound: code=%d kept=%v, want 200 and kept", w.Code, kept)
	}
}

// A subscription body larger than a push subscription ever is refused before
// it is decoded. Red when the body is read whole.
func TestPushSubscribeRefusesAnOversizedBody(t *testing.T) {
	s := newNotifTestServer(t)
	body := `{"endpoint":"https://fcm.googleapis.com/fcm/send/x",` + pushKeys + `,"pad":"` + strings.Repeat("x", maxPushSubscribeBytes) + `"}`
	w := httptest.NewRecorder()
	s.handlePushSubscribe(w, notifReq(notifCtx("u1", "t1"), "POST", "/api/v1/notifications/push/subscriptions", body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("an oversized body: code=%d, want 400", w.Code)
	}
	if subs, _ := s.cfg.PushSubscriptions.ListForUsers(context.Background(), []string{"u1"}); len(subs) != 0 {
		t.Fatalf("an oversized body was stored: %+v", subs)
	}
}

// The sink the server installs reaches push services through the SSRF guard:
// on a cloud server, a test push to a subscription on a loopback address
// opens no connection to it. Red when the sink has no client (webpush-go's default
// one), or a client that does not refuse private addresses.
func TestPushSinkDialsThroughTheSSRFGuard(t *testing.T) {
	// Count the connections the listener accepts, not the requests it
	// serves: an unguarded dial to loopback fails the TLS check on the test
	// certificate, after it has already connected.
	var hits atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			hits.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	priv, pub, err := webpushgo.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	store := webpush.NewMemSubscriptionStore()
	s := New(Config{
		WorkDir:                 t.TempDir(),
		StoreDir:                t.TempDir(),
		DisableAuth:             true,
		SkipProjectRegistration: true,
		PushSubscriptions:       store,
		NotificationPrefs:       usernotify.NewMemPrefsStore(),
		NotificationSent:        usernotify.NewMemSentStore(),
		WebPushVAPIDPublicKey:   pub,
		WebPushVAPIDPrivateKey:  priv,
		WebPushSubscriber:       "ops@example.org",
	}, iterlog.New(iterlog.LevelError, nil))
	s.cfg.Mode = "cloud"
	if s.pushSinkOptions().HTTPClient == nil {
		t.Fatal("the server builds the push sink without a client: every push would be refused")
	}
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	if err := store.Upsert(context.Background(), &webpush.Subscription{
		UserID: "u1", Endpoint: srv.URL + "/push",
		P256dh: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
	}); err != nil {
		t.Fatal(err)
	}
	s.startUserNotify()
	if s.pushSink == nil {
		t.Fatal("startUserNotify installed no push sink")
	}
	w := httptest.NewRecorder()
	s.handlePushTest(w, notifReq(notifCtx("u1", "t1"), "POST", "/api/v1/notifications/push/test", ""))
	if n := hits.Load(); n != 0 {
		t.Fatalf("the test push connected to %s %d time(s): the sink dials loopback (code=%d)", srv.URL, n, w.Code)
	}
	if w.Code == http.StatusOK {
		t.Fatalf("the test push to a loopback endpoint answered 200: body=%s", w.Body.String())
	}
}
