package webpush

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	wp "github.com/SherClockHolmes/webpush-go"
)

// A sink without an HTTP client refuses to send. webpush-go would otherwise
// take the nil *http.Client as a client and panic in net/http (a crash of the
// process), or, given no client at all, use its default one, which dials any
// address. Valid keys, so the push would reach the client. Red when the push
// reaches webpush-go without a client.
func TestSinkWithoutAClientRefusesToSend(t *testing.T) {
	priv, pub, err := wp.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	s := NewSink(NewMemSubscriptionStore(), SinkOptions{VAPIDPublicKey: pub, VAPIDPrivateKey: priv, Subscriber: "ops@example.org"}, nil)
	err = s.push(context.Background(), []byte("{}"), &Subscription{
		Endpoint: "https://fcm.googleapis.com/fcm/send/x",
		P256dh:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	})
	if err == nil || !strings.Contains(err.Error(), "no HTTP client") {
		t.Fatalf("push without a client: err = %v, want a refusal", err)
	}
}
