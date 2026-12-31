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

func TestHasExplicitEmailOptIn(t *testing.T) {
	when := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		state, level string
		at           time.Time
		want         bool
	}{
		{"SUBSCRIBED", "SINGLE_OPT_IN", when, true},
		{"SUBSCRIBED", "CONFIRMED_OPT_IN", when, true},
		{"SUBSCRIBED", "UNKNOWN", when, false},
		{"SUBSCRIBED", "", when, false},
		{"SUBSCRIBED", "SINGLE_OPT_IN", time.Time{}, false},
		{"PENDING", "CONFIRMED_OPT_IN", when, false},
		{"NOT_SUBSCRIBED", "SINGLE_OPT_IN", when, false},
	}
	for _, tt := range tests {
		if got := HasExplicitEmailOptIn(tt.state, tt.level, tt.at); got != tt.want {
			t.Errorf("HasExplicitEmailOptIn(%q, %q, %v) = %v, want %v", tt.state, tt.level, tt.at, got, tt.want)
		}
	}
}

func TestDecodeEmailConsentWebhookPayload(t *testing.T) {
	body := []byte(`{"customer_id":706405506930370084,"email_address":"bob@example.test","email_marketing_consent":{"state":"subscribed","opt_in_level":"single_opt_in","consent_updated_at":"2026-12-30T10:00:00Z"}}`)
	customer, err := decodeWebhookCustomer(body)
	if err != nil {
		t.Fatal(err)
	}
	if customer.ID != 706405506930370084 || customer.Email != "bob@example.test" {
		t.Fatalf("decoded customer identity = (%d, %q)", customer.ID, customer.Email)
	}
	if customer.EmailMarketingConsent.OptInLevel != "single_opt_in" || customer.EmailMarketingConsent.ConsentUpdatedAt.IsZero() {
		t.Fatalf("decoded consent evidence = %#v", customer.EmailMarketingConsent)
	}
}

func TestResolveSubscriptionStatusFailsClosed(t *testing.T) {
	when := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name, state, level, localStatus, want string
		at, localUpdated                      time.Time
		hasLocal                              bool
	}{
		{"explicit opt-in", "subscribed", "single_opt_in", "", "confirmed", when, time.Time{}, false},
		{"unknown opt-in method", "subscribed", "unknown", "", "unconfirmed", when, time.Time{}, false},
		{"missing consent time", "subscribed", "single_opt_in", "", "unconfirmed", time.Time{}, time.Time{}, false},
		{"pending", "pending", "confirmed_opt_in", "", "unconfirmed", when, time.Time{}, false},
		{"not subscribed", "not_subscribed", "single_opt_in", "", "unconfirmed", when, time.Time{}, false},
		{"explicit unsubscribe", "unsubscribed", "single_opt_in", "", "unsubscribed", when, time.Time{}, false},
		{"local unsubscribe preserved", "subscribed", "single_opt_in", "unsubscribed", "unsubscribed", when, when, true},
		{"newer explicit opt-in can revive", "subscribed", "single_opt_in", "unsubscribed", "confirmed", when.Add(time.Second), when, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveSubscriptionStatus(ParseConsent(tt.state), tt.level, tt.at, tt.localStatus, tt.localUpdated, tt.hasLocal)
			if got != tt.want {
				t.Fatalf("resolveSubscriptionStatus() = %q, want %q", got, tt.want)
			}
		})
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
