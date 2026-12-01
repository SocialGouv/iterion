package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/deeplink"
	"github.com/SocialGouv/iterion/pkg/secure/httpdial"
	"github.com/SocialGouv/iterion/pkg/usernotify"
	"github.com/SocialGouv/iterion/pkg/usernotify/webpush"
)

// pushSendTimeout bounds one delivery to a push service.
const pushSendTimeout = 30 * time.Second

// The bounds keep one subscription small: every notification sends to it,
// and every registration reads the account's subscriptions back.
const (
	maxPushEndpointBytes  = 4096
	maxPushSubscribeBytes = 8 << 10
)

// Each registration and each test push makes the server act on a URL the
// user supplied: both are rate-limited per client and per account.
var (
	pushSubscribeBucket = authBucketCfg{rate: 1.0 / 6.0, burst: 10} // 10/min sustained, burst 10
	pushTestBucket      = authBucketCfg{rate: 1.0 / 30.0, burst: 3} // 2/min sustained, burst 3
)

// pushAccountKey keys a push route's second rate-limit tier on the signed-in
// account, so one account cycling addresses still meets its own bucket.
func pushAccountKey(tier string) func(*http.Request) string {
	return func(r *http.Request) string {
		id, ok := auth.FromContext(r.Context())
		if !ok || id.UserID == "" {
			return ""
		}
		return tier + ":user:" + id.UserID
	}
}

// validPushEndpoint refuses an endpoint the server must not POST to: a push
// service is reached over https, by a host the SSRF guard accepts. A literal
// private, loopback, link-local or metadata address is refused here; a name
// that resolves to one is refused when the push is sent (httpdial.SafeClient).
func validPushEndpoint(endpoint string, strict bool) error {
	if len(endpoint) > maxPushEndpointBytes {
		return fmt.Errorf("endpoint is %d bytes, over the %d-byte bound", len(endpoint), maxPushEndpointBytes)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("endpoint is not a URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("endpoint must be an https URL, got scheme %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("endpoint must not carry credentials")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("endpoint has no host")
	}
	// A push service's host is plain ASCII. A non-ASCII spelling is mapped
	// to another host when it is dialed, and a zone names an interface:
	// neither is what CheckHost below was shown.
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] == '%' {
			return fmt.Errorf("endpoint host %q is not a plain ASCII name or address", host)
		}
	}
	if err := httpdial.CheckHost(host, strict); err != nil {
		return fmt.Errorf("endpoint host refused: %w", err)
	}
	return nil
}

// webPushEnabled reports whether the web-push notification stack can run:
// a subscription store plus the shared VAPID keypair.
func (s *Server) webPushEnabled() bool {
	return s.cfg.PushSubscriptions != nil &&
		s.cfg.WebPushVAPIDPublicKey != "" &&
		s.cfg.WebPushVAPIDPrivateKey != ""
}

// registerNotificationRoutes wires the browser push-subscription CRUD, the
// per-user notification prefs, and the settings-page test push.
func (s *Server) registerNotificationRoutes() {
	pushSubscribeLimit := s.limitRoute("pushsub", pushSubscribeBucket, pushAccountKey("pushsub"))
	pushTestLimit := s.limitRoute("pushtest", pushTestBucket, pushAccountKey("pushtest"))
	s.mux.Handle("POST /api/v1/notifications/push/subscriptions", s.requireAuth(pushSubscribeLimit(s.handlePushSubscribe)))
	s.mux.Handle("DELETE /api/v1/notifications/push/subscriptions", s.requireAuth(http.HandlerFunc(s.handlePushUnsubscribe)))
	s.mux.Handle("GET /api/v1/notifications/prefs", s.requireAuth(http.HandlerFunc(s.handleGetNotificationPrefs)))
	s.mux.Handle("PUT /api/v1/notifications/prefs", s.requireAuth(http.HandlerFunc(s.handlePutNotificationPrefs)))
	s.mux.Handle("POST /api/v1/notifications/push/test", s.requireAuth(pushTestLimit(s.handlePushTest)))
}

// pushSubscriptionReq mirrors the browser PushSubscription.toJSON() shape.
type pushSubscriptionReq struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if !s.webPushEnabled() {
		s.httpErrorFor(w, r, http.StatusNotFound, "web push is not configured on this server")
		return
	}
	id, _ := auth.FromContext(r.Context())
	var req pushSubscriptionReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushSubscribeBytes)).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid subscription payload: %v", err)
		return
	}
	if req.Endpoint == "" || req.Keys.P256dh == "" || req.Keys.Auth == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "subscription requires endpoint, keys.p256dh and keys.auth")
		return
	}
	if err := validPushEndpoint(req.Endpoint, s.outboundStrict()); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid push subscription: %v", err)
		return
	}
	sub := &webpush.Subscription{
		TenantID:  id.TeamID,
		UserID:    id.UserID,
		Endpoint:  req.Endpoint,
		P256dh:    req.Keys.P256dh,
		Auth:      req.Keys.Auth,
		UserAgent: r.UserAgent(),
	}
	// An access token outlives its account's deactivation or erasure by up
	// to its TTL: the subscription — endpoint, keys, user agent — is read
	// against the account's standing before the write, and again after it,
	// so one that lands behind an erasure's deletion of the subscriptions is
	// taken back rather than kept under the pseudonym.
	if refused, err := s.accountRefusesSignIn(r.Context(), id.UserID); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "read the account's standing: %v", err)
		return
	} else if refused {
		s.httpErrorFor(w, r, http.StatusForbidden, "this account is deactivated or erased")
		return
	}
	known := false
	if limit := s.cfg.WebPushMaxSubscriptions; limit > 0 {
		subs, err := s.cfg.PushSubscriptions.ListForUsers(r.Context(), []string{id.UserID})
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "count the account's push subscriptions: %v", err)
			return
		}
		for _, existing := range subs {
			if existing.Endpoint == sub.Endpoint {
				known = true
				break
			}
		}
		if !known && len(subs) >= limit {
			s.httpErrorFor(w, r, http.StatusConflict, "this account already has %d push subscriptions, the limit (ITERION_WEBPUSH_MAX_SUBSCRIPTIONS): turn notifications off in another browser first", len(subs))
			return
		}
	}
	if err := s.cfg.PushSubscriptions.Upsert(r.Context(), sub); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "store subscription: %v", err)
		return
	}
	// The count above and the write are two steps, so concurrent
	// registrations (or two replicas) can all pass it. A NEW endpoint is
	// counted again after its write and taken back if the account is over
	// the bound, so concurrent new registrations cannot all land past it
	// (racing ones may all be refused, even with room left). A known
	// endpoint is a refresh and never taken back: a refresh that races an
	// unsubscribe or a prune of the same endpoint inserts it again uncounted,
	// so an account can end past the bound by at most its burst of
	// registrations (#3977).
	if limit := s.cfg.WebPushMaxSubscriptions; limit > 0 && !known {
		subs, err := s.cfg.PushSubscriptions.ListForUsers(r.Context(), []string{id.UserID})
		if over := len(subs) > limit; err != nil || over {
			if derr := s.cfg.PushSubscriptions.DeleteByEndpoint(r.Context(), id.UserID, sub.Endpoint); derr != nil {
				err = errors.Join(err, fmt.Errorf("take back the subscription just written: %w", derr))
			}
			if err != nil {
				s.httpErrorFor(w, r, http.StatusInternalServerError, "re-count the account's push subscriptions after the write: %v", err)
				return
			}
			s.httpErrorFor(w, r, http.StatusConflict, "this account already has %d push subscriptions, the limit (ITERION_WEBPUSH_MAX_SUBSCRIPTIONS): turn notifications off in another browser first", limit)
			return
		}
	}
	if refused, err := s.accountRefusesSignIn(r.Context(), id.UserID); err != nil || refused {
		if derr := s.cfg.PushSubscriptions.DeleteByEndpoint(r.Context(), id.UserID, sub.Endpoint); derr != nil {
			err = errors.Join(err, fmt.Errorf("take back the subscription just written: %w", derr))
		}
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "re-read the account's standing after the write: %v", err)
			return
		}
		s.httpErrorFor(w, r, http.StatusForbidden, "this account is deactivated or erased")
		return
	}
	s.writeJSONFor(w, r, map[string]any{"ok": true})
}

// accountRefusesSignIn reports whether userID's account refuses sign-ins
// (deactivated or erased). No identity store (local mode) holds no account
// to refuse.
func (s *Server) accountRefusesSignIn(ctx context.Context, userID string) (bool, error) {
	st := s.authStore()
	if st == nil || userID == "" {
		return false, nil
	}
	u, err := st.GetUser(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("read account %s: %w", userID, err)
	}
	return u.Status.SignInRefused(), nil
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if !s.webPushEnabled() {
		s.httpErrorFor(w, r, http.StatusNotFound, "web push is not configured on this server")
		return
	}
	id, _ := auth.FromContext(r.Context())
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Endpoint == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "endpoint required")
		return
	}
	if err := s.cfg.PushSubscriptions.DeleteByEndpoint(r.Context(), id.UserID, req.Endpoint); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "delete subscription: %v", err)
		return
	}
	s.writeJSONFor(w, r, map[string]any{"ok": true})
}

func (s *Server) handleGetNotificationPrefs(w http.ResponseWriter, r *http.Request) {
	if s.cfg.NotificationPrefs == nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "notification prefs are not available on this server")
		return
	}
	id, _ := auth.FromContext(r.Context())
	p, err := s.cfg.NotificationPrefs.Get(r.Context(), id.TeamID, id.UserID)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "load prefs: %v", err)
		return
	}
	scope := usernotify.ScopeOwn
	if p != nil {
		scope = p.Scope
	}
	s.writeJSONFor(w, r, map[string]any{"scope": scope})
}

func (s *Server) handlePutNotificationPrefs(w http.ResponseWriter, r *http.Request) {
	if s.cfg.NotificationPrefs == nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "notification prefs are not available on this server")
		return
	}
	id, _ := auth.FromContext(r.Context())
	var req struct {
		Scope usernotify.Scope `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid prefs payload: %v", err)
		return
	}
	if !usernotify.ValidScope(req.Scope) {
		s.httpErrorFor(w, r, http.StatusBadRequest, "scope must be %q or %q", usernotify.ScopeOwn, usernotify.ScopeTeam)
		return
	}
	if err := s.cfg.NotificationPrefs.Set(r.Context(), &usernotify.Prefs{
		TenantID: id.TeamID,
		UserID:   id.UserID,
		Scope:    req.Scope,
	}); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "save prefs: %v", err)
		return
	}
	s.writeJSONFor(w, r, map[string]any{"scope": req.Scope})
}

// handlePushTest sends a canned notification to the CURRENT user only — the
// settings page's "does it reach this browser?" smoke test.
func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if s.pushSink == nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "web push is not configured on this server")
		return
	}
	id, _ := auth.FromContext(r.Context())
	n := usernotify.Notification{
		Kind:     usernotify.KindHumanInputRequested,
		TenantID: id.TeamID,
		UserIDs:  []string{id.UserID},
		Title:    "Test notification",
		Body:     "Push notifications are working — a run waiting for your input will look like this.",
		Link:     deeplink.Runs(s.cfg.PublicURL),
		Tag:      "iterion-test",
	}
	if err := s.pushSink.Deliver(r.Context(), n); err != nil {
		s.httpErrorFor(w, r, http.StatusBadGateway, "test push failed: %v", err)
		return
	}
	s.writeJSONFor(w, r, map[string]any{"ok": true})
}
