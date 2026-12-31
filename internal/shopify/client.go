package shopify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
)

const DefaultAPIVersion = "2026-10"

// Client calls Shopify's versioned Admin GraphQL API. It uses only the
// customer read/write scopes and retries only transient failures and 429s.
type Client struct {
	Shop, ClientID, ClientSecret, Version string
	HTTP                 *http.Client
	Sleep                func(context.Context, time.Duration) error
	tokenMu sync.Mutex
	token string
	tokenExpiresAt time.Time
	refreshToken string
	DB *sqlx.DB
}

type Customer struct {
	ID, Email, FirstName, LastName string
	Consent                        Consent
	ConsentOptInLevel              string
	ConsentUpdatedAt               time.Time
	UpdatedAt                      time.Time
}

type customerPage struct {
	Data struct {
		Customers struct {
			Edges []struct{ Node struct {
				ID string `json:"id"`
				DefaultEmailAddress struct {
					EmailAddress string `json:"emailAddress"`
					MarketingState string `json:"marketingState"`
					MarketingOptInLevel string `json:"marketingOptInLevel"`
					MarketingUpdatedAt time.Time `json:"marketingUpdatedAt"`
				} `json:"defaultEmailAddress"`
				FirstName string `json:"firstName"`
				LastName string `json:"lastName"`
				UpdatedAt time.Time `json:"updatedAt"`
			} `json:"node"` } `json:"edges"`
			PageInfo struct { HasNextPage bool `json:"hasNextPage"`; EndCursor string `json:"endCursor"` } `json:"pageInfo"`
		} `json:"customers"`
	} `json:"data"`
	Errors []struct { Message string `json:"message"` } `json:"errors"`
}

// Customers iterates all customers with cursor pagination. Callback failures
// stop the import immediately so callers can safely resume from their own
// durable cursor.
func (c *Client) Customers(ctx context.Context, visit func(Customer) error) error {
	if err := c.validate(); err != nil { return err }
	cursor := ""
	for {
		q := `query($after:String){ customers(first:100, after:$after, sortKey:ID){ edges{ node{ id defaultEmailAddress{ emailAddress marketingState marketingOptInLevel marketingUpdatedAt } firstName lastName updatedAt } } pageInfo{ hasNextPage endCursor } } }`
		var page customerPage
		if err := c.graphql(ctx, q, map[string]any{"after": nullable(cursor)}, &page); err != nil { return err }
		for _, edge := range page.Data.Customers.Edges {
			n := edge.Node
			if err := visit(Customer{ID:n.ID, Email:n.DefaultEmailAddress.EmailAddress, FirstName:n.FirstName, LastName:n.LastName, Consent:ParseConsent(n.DefaultEmailAddress.MarketingState), ConsentOptInLevel:n.DefaultEmailAddress.MarketingOptInLevel, ConsentUpdatedAt:n.DefaultEmailAddress.MarketingUpdatedAt, UpdatedAt:n.UpdatedAt}); err != nil { return err }
		}
		if !page.Data.Customers.PageInfo.HasNextPage { return nil }
		if page.Data.Customers.PageInfo.EndCursor == "" || page.Data.Customers.PageInfo.EndCursor == cursor { return errors.New("shopify returned an invalid pagination cursor") }
		cursor = page.Data.Customers.PageInfo.EndCursor
	}
}

// SetEmailConsent records an explicit unsubscribe in Shopify. It intentionally
// offers no subscribe operation: Listmonk status alone is not valid opt-in.
func (c *Client) Unsubscribe(ctx context.Context, customerID string, at time.Time) error {
	if err := c.validate(); err != nil { return err }
	if !strings.HasPrefix(customerID, "gid://shopify/Customer/") { return errors.New("invalid Shopify customer ID") }
	if at.IsZero() { at = time.Now().UTC() }
	q := `mutation($input:CustomerEmailMarketingConsentUpdateInput!){ customerEmailMarketingConsentUpdate(input:$input){ userErrors{ message } } }`
	vars := map[string]any{"input":map[string]any{"customerId":customerID,"emailMarketingConsent":map[string]any{"marketingState":"UNSUBSCRIBED","consentUpdatedAt":at.UTC().Format(time.RFC3339Nano)}}}
	var result struct { Data struct { Update struct { UserErrors []struct{Message string `json:"message"`} `json:"userErrors"` } `json:"customerEmailMarketingConsentUpdate"` } `json:"data"`; Errors []struct{Message string `json:"message"`} `json:"errors"` }
	if err := c.graphql(ctx,q,vars,&result); err != nil { return err }
	if len(result.Data.Update.UserErrors)>0 { return fmt.Errorf("shopify rejected consent update: %s",result.Data.Update.UserErrors[0].Message) }
	return nil
}

func nullable(s string) any { if s == "" { return nil }; return s }
func (c *Client) validate() error {
	if c.Shop == "" || c.ClientID == "" || c.ClientSecret == "" { return errors.New("Shopify app must be authorized before API access") }
	return nil
}

// accessToken returns a valid stored offline token and rotates it with Shopify
// when it is close to expiry.
func (c *Client) accessToken(ctx context.Context) (string,error) {
	c.tokenMu.Lock();defer c.tokenMu.Unlock()
	if c.token!="" && time.Now().Add(2*time.Minute).Before(c.tokenExpiresAt){return c.token,nil}
	if c.refreshToken=="" { return "", errors.New("Shopify app authorization is required") }
	values:=url.Values{"grant_type":{"refresh_token"},"client_id":{c.ClientID},"client_secret":{c.ClientSecret},"refresh_token":{c.refreshToken}}
	sleep:=c.Sleep;if sleep==nil{sleep=sleepContext}
	var result struct{AccessToken string `json:"access_token"`;RefreshToken string `json:"refresh_token"`;ExpiresIn int `json:"expires_in"`}
	var last error
	for attempt:=0;attempt<5;attempt++ {
		req,err:=http.NewRequestWithContext(ctx,http.MethodPost,"https://"+strings.TrimSuffix(c.Shop,"/")+"/admin/oauth/access_token",strings.NewReader(values.Encode()));if err!=nil{return "",err}
		req.Header.Set("Content-Type","application/x-www-form-urlencoded")
		resp,err:=c.httpClient().Do(req)
		if err!=nil {last=err} else {
			body,readErr:=io.ReadAll(io.LimitReader(resp.Body,1<<20));retry:=retryAfter(resp.Header.Get("Retry-After"));status:=resp.StatusCode;resp.Body.Close()
			if readErr!=nil{last=readErr} else if status>=200&&status<300 {if err:=json.Unmarshal(body,&result);err!=nil{return "",fmt.Errorf("decode Shopify token response: %w",err)};last=nil;break} else if status==http.StatusTooManyRequests||status>=500 {last=fmt.Errorf("Shopify token endpoint temporarily returned HTTP %d",status);if retry>0{if err:=sleep(ctx,retry);err!=nil{return "",err};continue}} else {return "",fmt.Errorf("Shopify token endpoint returned HTTP %d",status)}
		}
		if attempt<4 {if err:=sleep(ctx,time.Duration(1<<attempt)*time.Second);err!=nil{return "",err}}
	}
	if last!=nil{return "",fmt.Errorf("Shopify token request failed after retries: %w",last)}
	if result.AccessToken==""||result.ExpiresIn<1{return "",errors.New("Shopify token response did not include a valid token lifetime")}
	c.token=result.AccessToken;c.tokenExpiresAt=time.Now().Add(time.Duration(result.ExpiresIn)*time.Second);if result.RefreshToken!=""{c.refreshToken=result.RefreshToken};if c.DB!=nil{_,_=c.DB.Exec(`UPDATE shopify_integration_settings SET access_token=$1,refresh_token=$2,token_expires_at=$3 WHERE singleton=TRUE`,c.token,c.refreshToken,c.tokenExpiresAt)}
	return c.token,nil
}

func (c *Client) httpClient()*http.Client {if c.HTTP!=nil{return c.HTTP};return &http.Client{Timeout:20*time.Second}}

func (c *Client) graphql(ctx context.Context, query string, variables any, out any) error {
	version := c.Version; if version == "" { version = DefaultAPIVersion }
	httpClient := c.httpClient()
	sleep := c.Sleep; if sleep == nil { sleep = sleepContext }
	endpoint := "https://"+strings.TrimSuffix(c.Shop,"/")+"/admin/api/"+url.PathEscape(version)+"/graphql.json"
	payload, _ := json.Marshal(map[string]any{"query":query,"variables":variables})
	var last error
	for attempt:=0; attempt<5; attempt++ {
		token,tokenErr:=c.accessToken(ctx);if tokenErr!=nil{return tokenErr}
		req, err := http.NewRequestWithContext(ctx,http.MethodPost,endpoint,bytes.NewReader(payload)); if err != nil{return err}
		req.Header.Set("Content-Type","application/json"); req.Header.Set("X-Shopify-Access-Token",token)
		resp, err := httpClient.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20)); resp.Body.Close()
			if readErr != nil { last=readErr } else if resp.StatusCode>=200 && resp.StatusCode<300 {
				var envelope struct { Errors []struct{Message string `json:"message"`; Extensions struct{Code string `json:"code"`} `json:"extensions"`} `json:"errors"` }
				if err:=json.Unmarshal(body,&envelope); err!=nil{return fmt.Errorf("decode Shopify response: %w",err)}
				if len(envelope.Errors)>0 {
					if envelope.Errors[0].Extensions.Code!="THROTTLED" && !strings.Contains(strings.ToUpper(envelope.Errors[0].Message),"THROTTL") { return fmt.Errorf("Shopify GraphQL error: %s",envelope.Errors[0].Message) }
					last=errors.New("Shopify GraphQL rate limit")
				} else {
				if err:=json.Unmarshal(body,out); err!=nil{return fmt.Errorf("decode Shopify response: %w",err)}
				return nil
				}
			} else if resp.StatusCode==http.StatusTooManyRequests || resp.StatusCode>=500 {
				last=fmt.Errorf("Shopify temporarily returned HTTP %d",resp.StatusCode)
				if retry:=retryAfter(resp.Header.Get("Retry-After"));retry>0 { if err:=sleep(ctx,retry);err!=nil{return err};continue }
			} else if resp.StatusCode==http.StatusUnauthorized {
				c.tokenMu.Lock();c.token="";c.tokenExpiresAt=time.Time{};c.tokenMu.Unlock()
				last=errors.New("Shopify access token was rejected")
			} else { return fmt.Errorf("Shopify returned HTTP %d",resp.StatusCode) }
		} else { last=err }
		if attempt<4 { delay:=time.Duration(1<<attempt)*time.Second; if err:=sleep(ctx,delay); err!=nil{return err} }
	}
	return fmt.Errorf("Shopify request failed after retries: %w",last)
}

func retryAfter(v string) time.Duration {
	if seconds,err:=strconv.Atoi(v);err==nil&&seconds>0{return time.Duration(seconds)*time.Second}
	if at,err:=http.ParseTime(v);err==nil&&time.Until(at)>0{return time.Until(at)}
	return 0
}
func sleepContext(ctx context.Context, d time.Duration) error { t:=time.NewTimer(d); defer t.Stop(); select {case <-ctx.Done():return ctx.Err();case <-t.C:return nil} }
