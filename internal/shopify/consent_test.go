package shopify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"
)

func TestParseConsent(t *testing.T) {
	tests := map[string]Consent{
		"SUBSCRIBED": ConsentSubscribed, "unsubscribed": ConsentUnsubscribed,
		"PENDING": ConsentPending, "": ConsentUnknown, "unknown": ConsentUnknown,
		"NOT_SUBSCRIBED": ConsentUnknown, "INVALID": ConsentUnknown, "REDACTED": ConsentUnknown,
	}
	for in, want := range tests {
		if got := ParseConsent(in); got != want {
			t.Errorf("ParseConsent(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveConsentPrivacyDefaults(t *testing.T) {
	t0 := time.Unix(100, 0)
	tests := []struct {
		name string
		shopify, listmonk Consent
		sa, la time.Time
		want Consent
	}{
		{"both subscribed", ConsentSubscribed, ConsentSubscribed, t0, t0, ConsentSubscribed},
		{"shopify subscribed listmonk unsubscribed unresolved", ConsentSubscribed, ConsentUnsubscribed, time.Time{}, time.Time{}, ConsentUnsubscribed},
		{"shopify unsubscribed listmonk subscribed", ConsentUnsubscribed, ConsentSubscribed, t0, t0.Add(time.Second), ConsentUnsubscribed},
		{"explicit newer Shopify opt in", ConsentSubscribed, ConsentUnsubscribed, t0.Add(time.Second), t0, ConsentSubscribed},
		{"unknown and subscribed", ConsentUnknown, ConsentSubscribed, t0, t0, ConsentUnsubscribed},
		{"subscribed and unknown", ConsentSubscribed, ConsentUnknown, t0, t0, ConsentUnsubscribed},
		{"pending and subscribed", ConsentPending, ConsentSubscribed, t0, t0, ConsentUnsubscribed},
		{"subscription with no reliable timestamps", ConsentSubscribed, ConsentUnsubscribed, t0, time.Time{}, ConsentUnsubscribed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveConsent(tt.shopify, tt.listmonk, tt.sa, tt.la); got != tt.want {
				t.Fatalf("ResolveConsent() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVerifyWebhook(t *testing.T) {
	body, secret := []byte(`{"id":123}`), "test-secret"
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write(body)
	sig := base64.StdEncoding.EncodeToString(h.Sum(nil))
	if !VerifyWebhook(body, sig, secret) {
		t.Fatal("valid webhook signature rejected")
	}
	for _, tc := range []struct{ body []byte; sig, secret string }{
		{body, "bad", secret}, {append(body, '!'), sig, secret}, {body, sig, "wrong"}, {body, sig, ""},
	} {
		if VerifyWebhook(tc.body, tc.sig, tc.secret) {
			t.Fatal("invalid webhook signature accepted")
		}
	}
}
