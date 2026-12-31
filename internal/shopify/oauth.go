package shopify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Syncer) SaveOAuthState(ctx context.Context, state, shop string, expires time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE shopify_integration_settings SET oauth_state=$1,shop=$2,oauth_state_expires_at=$3 WHERE singleton=TRUE`, state, shop, expires)
	return err
}

func verifyOAuthHMAC(q url.Values, secret string) bool {
	want := q.Get("hmac")
	if want == "" { return false }
	keys := make([]string, 0, len(q)); for k := range q { if k != "hmac" && k != "signature" { keys = append(keys, k) } }; sort.Strings(keys)
	parts := make([]string, 0, len(keys)); for _, k := range keys { parts = append(parts, k+"="+strings.Join(q[k], ",")) }
	h := hmac.New(sha256.New, []byte(secret)); _, _ = h.Write([]byte(strings.Join(parts, "&")))
	got, err := hex.DecodeString(want); return err == nil && hmac.Equal(got, h.Sum(nil))
}

func (s *Syncer) CompleteOAuth(ctx context.Context, query url.Values, shop, code, state, timestamp, webhookURL string) error {
	if code == "" || state == "" || timestamp == "" { return errors.New("incomplete Shopify authorization callback") }
	unix,err:=strconv.ParseInt(timestamp,10,64);if err!=nil||time.Since(time.Unix(unix,0))>10*time.Minute||time.Until(time.Unix(unix,0))>2*time.Minute{return errors.New("stale Shopify authorization callback")}
	if !strings.HasSuffix(strings.ToLower(shop), ".myshopify.com") || strings.ContainsAny(shop, "/:?#") { return errors.New("invalid Shopify shop") }
	if !verifyOAuthHMAC(query, s.Client.ClientSecret) { return errors.New("invalid Shopify authorization HMAC") }
	var savedShop, savedState string; var expires sql.NullTime
	if err := s.DB.QueryRowxContext(ctx, `SELECT shop,oauth_state,oauth_state_expires_at FROM shopify_integration_settings WHERE singleton=TRUE FOR UPDATE`).Scan(&savedShop,&savedState,&expires); err != nil { return err }
	if savedShop != shop || savedState != state || !expires.Valid || time.Now().After(expires.Time) { return errors.New("Shopify authorization state expired or mismatched") }
	values := url.Values{"client_id":{s.Client.ClientID},"client_secret":{s.Client.ClientSecret},"code":{code},"grant_type":{"authorization_code"},"expiring":{"1"}}
	req, err := http.NewRequestWithContext(ctx,http.MethodPost,"https://"+shop+"/admin/oauth/access_token",strings.NewReader(values.Encode())); if err != nil { return err }; req.Header.Set("Content-Type","application/x-www-form-urlencoded")
	resp, err := s.Client.httpClient().Do(req); if err != nil { return err }; defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 { return fmt.Errorf("Shopify token exchange returned HTTP %d",resp.StatusCode) }
	var token struct { Access string `json:"access_token"`; Refresh string `json:"refresh_token"`; Expires int `json:"expires_in"` }
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil { return err }; if token.Access == "" || token.Refresh == "" || token.Expires < 1 { return errors.New("Shopify did not return expiring offline credentials") }
	s.Client.Shop=shop; s.Client.token=token.Access; s.Client.tokenExpiresAt=time.Now().Add(time.Duration(token.Expires)*time.Second)
	_, err = s.DB.ExecContext(ctx,`UPDATE shopify_integration_settings SET shop=$1,access_token=$2,refresh_token=$3,token_expires_at=$4,oauth_state='',oauth_state_expires_at=NULL WHERE singleton=TRUE`,shop,token.Access,token.Refresh,s.Client.tokenExpiresAt)
	if err!=nil{return err};s.WebhookURL=webhookURL
	return s.Client.RegisterWebhooks(ctx,webhookURL)
}

func (c *Client) RegisterWebhooks(ctx context.Context, endpoint string) error {
	var existing struct { Data struct { Subs struct { Nodes []struct { Topic string `json:"topic"`; URI string `json:"uri"` } `json:"nodes"` } `json:"webhookSubscriptions"` } `json:"data"` }
	if err:=c.graphql(ctx,`query{webhookSubscriptions(first:100){nodes{topic uri}}}`,nil,&existing);err!=nil{return err}
	for _, topic := range []string{"CUSTOMERS_CREATE","CUSTOMERS_UPDATE","CUSTOMERS_EMAIL_MARKETING_CONSENT_UPDATE","CUSTOMERS_DELETE","CUSTOMERS_REDACT"} {
		found:=false;for _,sub:=range existing.Data.Subs.Nodes{if sub.Topic==topic&&sub.URI==endpoint{found=true;break}};if found{continue}
		q := `mutation($topic:WebhookSubscriptionTopic!,$sub:WebhookSubscriptionInput!){webhookSubscriptionCreate(topic:$topic,webhookSubscription:$sub){userErrors{message}}}`
		var out struct { Data struct { Create struct { UserErrors []struct{Message string `json:"message"`} `json:"userErrors"` } `json:"webhookSubscriptionCreate"` } `json:"data"` }
		if err:=c.graphql(ctx,q,map[string]any{"topic":topic,"sub":map[string]any{"callbackUrl":endpoint,"format":"JSON"}},&out);err!=nil{return err}; if len(out.Data.Create.UserErrors)>0{return fmt.Errorf("Shopify webhook registration failed: %s",out.Data.Create.UserErrors[0].Message)}
	}
	return nil
}

