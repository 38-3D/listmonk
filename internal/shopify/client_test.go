package shopify

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCustomersPaginatesAndReadsConsent(t *testing.T) {
	var calls int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-Shopify-Access-Token") != "token" { t.Error("missing access token") }
		if calls == 1 { fmt.Fprint(w, `{"data":{"customers":{"edges":[{"node":{"id":"gid://shopify/Customer/1","defaultEmailAddress":{"emailAddress":"a@example.test","marketingState":"SUBSCRIBED","marketingOptInLevel":"SINGLE_OPT_IN","marketingUpdatedAt":"2025-12-01T00:00:00Z"},"firstName":"A","lastName":"B","updatedAt":"2026-01-01T00:00:00Z"}}],"pageInfo":{"hasNextPage":true,"endCursor":"cursor-1"}}}}`); return }
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"after":"cursor-1"`) { t.Error("second page did not use cursor") }
		fmt.Fprint(w, `{"data":{"customers":{"edges":[{"node":{"id":"gid://shopify/Customer/2","defaultEmailAddress":{"emailAddress":"b@example.test","marketingState":"PENDING"},"updatedAt":"2026-01-02T00:00:00Z"}}],"pageInfo":{"hasNextPage":false,"endCursor":"cursor-2"}}}}`)
	}))
	defer s.Close()
	c := &Client{Shop: strings.TrimPrefix(s.URL,"http://"), ClientID:"client", ClientSecret:"secret", token:"token",tokenExpiresAt:time.Now().Add(time.Hour),HTTP:s.Client(), Sleep:func(context.Context,time.Duration)error{return nil}}
	// httptest uses HTTP; rewrite only the client endpoint scheme through a test transport.
	c.Shop = "shop.example.test"
	c.HTTP = &http.Client{Transport:roundTripFunc(func(r *http.Request)(*http.Response,error){ r.URL.Scheme="http"; r.URL.Host=strings.TrimPrefix(s.URL,"http://"); return s.Client().Do(r) })}
	var got []Customer
	if err:=c.Customers(context.Background(),func(c Customer)error{got=append(got,c);return nil});err!=nil{t.Fatal(err)}
	if calls!=2 || len(got)!=2 { t.Fatalf("calls=%d customers=%d",calls,len(got)) }
	if got[0].Consent!=ConsentSubscribed || got[0].ConsentUpdatedAt.IsZero() { t.Fatalf("consent not parsed: %#v",got[0]) }
	if got[0].ConsentOptInLevel!="SINGLE_OPT_IN" { t.Fatalf("opt-in level not parsed: %#v",got[0]) }
	if got[1].Consent!=ConsentPending { t.Fatalf("pending became %q",got[1].Consent) }
}

type roundTripFunc func(*http.Request)(*http.Response,error)
func (f roundTripFunc) RoundTrip(r *http.Request)(*http.Response,error){return f(r)}

func TestGraphQLRetriesRateLimits(t *testing.T) {
	calls:=0
	s:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){calls++;if calls==1{w.WriteHeader(http.StatusTooManyRequests);return};fmt.Fprint(w,`{"data":{"customers":{"edges":[],"pageInfo":{"hasNextPage":false}}}}`)}))
	defer s.Close()
	c:=&Client{Shop:"shop.example.test",ClientID:"client",ClientSecret:"secret",token:"token",tokenExpiresAt:time.Now().Add(time.Hour),Sleep:func(context.Context,time.Duration)error{return nil},HTTP:&http.Client{Transport:roundTripFunc(func(r *http.Request)(*http.Response,error){r.URL.Scheme="http";r.URL.Host=strings.TrimPrefix(s.URL,"http://");return s.Client().Do(r)})}}
	if err:=c.Customers(context.Background(),func(Customer)error{return nil});err!=nil{t.Fatal(err)}
	if calls!=2{t.Fatalf("request attempts=%d, want 2",calls)}
}

func TestUnsubscribeUsesExplicitShopifyConsentMutation(t *testing.T) {
	var mutation string
	s:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
		if r.Header.Get("X-Shopify-Access-Token")!="token"{t.Error("mutation did not use stored offline access token")}
		body,_:=io.ReadAll(r.Body);mutation=string(body)
		fmt.Fprint(w,`{"data":{"customerEmailMarketingConsentUpdate":{"userErrors":[]}}}`)
	}))
	defer s.Close()
	c:=&Client{Shop:"shop.example.test",ClientID:"client",ClientSecret:"secret",token:"token",tokenExpiresAt:time.Now().Add(time.Hour),HTTP:&http.Client{Transport:roundTripFunc(func(r *http.Request)(*http.Response,error){r.URL.Scheme="http";r.URL.Host=strings.TrimPrefix(s.URL,"http://");return s.Client().Do(r)})},Sleep:func(context.Context,time.Duration)error{return nil}}
	at:=time.Date(2026,1,2,3,4,5,0,time.UTC)
	if err:=c.Unsubscribe(context.Background(),"gid://shopify/Customer/123",at);err!=nil{t.Fatal(err)}
	for _,want:=range []string{"customerEmailMarketingConsentUpdate","UNSUBSCRIBED","2026-01-02T03:04:05Z","gid://shopify/Customer/123"}{if !strings.Contains(mutation,want){t.Errorf("mutation body missing %q",want)}}
}

func TestRegisterWebhooksUsesSupportedAdminTopicsAndURIInput(t *testing.T) {
	var calls int
	var requestBodies []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		requestBodies = append(requestBodies, string(body))
		if calls == 1 {
			fmt.Fprint(w, `{"data":{"webhookSubscriptions":{"nodes":[]}}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"webhookSubscriptionCreate":{"userErrors":[]}}}`)
	}))
	defer s.Close()
	c := &Client{
		Shop: "shop.example.test", ClientID: "client", ClientSecret: "secret",
		token: "token", tokenExpiresAt: time.Now().Add(time.Hour),
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r.URL.Scheme = "http"
			r.URL.Host = strings.TrimPrefix(s.URL, "http://")
			return s.Client().Do(r)
		})},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	if err := c.RegisterWebhooks(context.Background(), "https://listmonk.example.test/shopify/webhook"); err != nil {
		t.Fatal(err)
	}
	if calls != 5 {
		t.Fatalf("request count=%d, want one query and four supported subscriptions", calls)
	}
	for _, body := range requestBodies[1:] {
		if !strings.Contains(body, `"uri":"https://listmonk.example.test/shopify/webhook"`) {
			t.Errorf("webhook mutation did not use the supported uri input: %s", body)
		}
		if strings.Contains(body, "CUSTOMERS_REDACT") || strings.Contains(body, "callbackUrl") {
			t.Errorf("webhook mutation contains unsupported input/topic: %s", body)
		}
	}
}

func TestCustomerNumericID(t *testing.T) {
	if got:=customerNumericID("gid://shopify/Customer/87");got!=87{t.Fatalf("parsed ID=%d",got)}
	if got:=customerNumericID("not-a-customer");got!=0{t.Fatalf("invalid ID parsed as %d",got)}
}
