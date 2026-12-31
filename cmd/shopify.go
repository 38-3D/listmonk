package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/knadh/koanf/v2"
	"github.com/knadh/listmonk/internal/auth"
	shopifysync "github.com/knadh/listmonk/internal/shopify"
	"github.com/labstack/echo/v5"
)

func initShopifySyncer(db *sqlx.DB, ko *koanf.Koanf, lo *log.Logger) *shopifysync.Syncer {
	if !ko.Bool("integrations.shopify.enabled") { return nil }
	clientID, secret := ko.String("integrations.shopify.client_id"), ko.String("integrations.shopify.client_secret")
	if clientID=="" || secret=="" { lo.Fatal("Shopify integration is enabled but client_id or client_secret is missing") }
	version:=ko.String("integrations.shopify.api_version");if version==""{version=shopifysync.DefaultAPIVersion}
	syncer:=&shopifysync.Syncer{DB:db,Client:&shopifysync.Client{ClientID:clientID,ClientSecret:secret,Version:version},WebhookSecret:secret,WebhookURL:strings.TrimRight(ko.String("app.root_url"),"/")+"/shopify/webhook",Log:lo}
	if err:=syncer.Initialize(context.Background());err!=nil{lo.Fatalf("error initializing Shopify audience list: %v",err)}
	return syncer
}

// ShopifyEndpointAuth protects operator endpoints using a signed-in Listmonk admin.
func (a *App) ShopifyEndpointAuth(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if a.shopify==nil { return echo.NewHTTPError(http.StatusNotFound,"Shopify integration is disabled") }
		if _, ok := c.Get(auth.UserHTTPCtxKey).(auth.User); !ok {
			return echo.NewHTTPError(http.StatusUnauthorized, "authentication required")
		}
		return next(c)
	}
}

func (a *App) ShopifyAuthStart(c *echo.Context) error {
	if a.shopify==nil{return echo.NewHTTPError(http.StatusNotFound,"Shopify integration is disabled")}
	var b [32]byte
	if _,err:=rand.Read(b[:]);err!=nil{return err}
	state:=base64.RawURLEncoding.EncodeToString(b[:])
	shop:=strings.TrimSpace(c.QueryParam("shop"))
	if !strings.HasSuffix(strings.ToLower(shop),".myshopify.com")||strings.ContainsAny(shop,"/:?#") {return echo.NewHTTPError(http.StatusBadRequest,"invalid Shopify shop domain")}
	if err:=a.shopify.SaveOAuthState(c.Request().Context(),state,shop,time.Now().Add(10*time.Minute));err!=nil{return err}
	stateCookie := &http.Cookie{
		Name: "shopify_oauth_state", Value: state, Path: a.urlCfg.URI("/shopify/auth"),
		MaxAge: 600, HttpOnly: true, Secure: strings.HasPrefix(a.urlCfg.RootURL, "https://"), SameSite: http.SameSiteLaxMode,
	}
	c.SetCookie(stateCookie)
	callback:=strings.TrimRight(a.urlCfg.RootURL,"/")+"/shopify/auth/callback"
	u:="https://"+shop+"/admin/oauth/authorize?client_id="+url.QueryEscape(a.shopify.Client.ClientID)+"&scope="+url.QueryEscape("read_customers,write_customers")+"&redirect_uri="+url.QueryEscape(callback)+"&state="+url.QueryEscape(state)
	return c.Redirect(http.StatusFound,u)
}

func (a *App) ShopifyAuthCallback(c *echo.Context) error {
	if a.shopify==nil{return echo.NewHTTPError(http.StatusNotFound,"Shopify integration is disabled")}
	stateCookie, err := c.Cookie("shopify_oauth_state")
	if err != nil || subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(c.QueryParam("state"))) != 1 {
		return echo.NewHTTPError(http.StatusUnauthorized,"Shopify authorization state is not bound to this browser")
	}
	webhookURL := strings.TrimRight(a.urlCfg.RootURL,"/")+"/shopify/webhook"
	if err:=a.shopify.CompleteOAuth(c.Request().Context(),c.Request().URL.Query(),c.QueryParam("shop"),c.QueryParam("code"),c.QueryParam("state"),c.QueryParam("timestamp"),webhookURL);err!=nil {
		a.log.Printf("Shopify authorization callback failed: %v", err)
		return echo.NewHTTPError(http.StatusUnauthorized,"Shopify authorization could not be verified or completed")
	}
	if err:=a.shopify.Client.RegisterWebhooks(c.Request().Context(),webhookURL);err!=nil {
		a.log.Printf("Shopify webhook registration failed; background retry scheduled (%v)",err)
	}
	c.SetCookie(&http.Cookie{Name:"shopify_oauth_state",Path:a.urlCfg.URI("/shopify/auth"),MaxAge:-1,HttpOnly:true,Secure:strings.HasPrefix(a.urlCfg.RootURL,"https://"),SameSite:http.SameSiteLaxMode})
	if _,err:=a.shopify.StartImport();err!=nil{a.log.Printf("Shopify initial import could not start (%T)",err)}
	return c.JSON(http.StatusOK,okResp{map[string]string{"status":"connected","shop":c.QueryParam("shop")}})
}

func (a *App) ShopifyWebhook(c *echo.Context) error {
	if a.shopify==nil{return echo.NewHTTPError(http.StatusNotFound,"Shopify integration is disabled")}
	body,err:=io.ReadAll(http.MaxBytesReader(c.Response(),c.Request().Body,1<<20));if err!=nil{return echo.NewHTTPError(http.StatusRequestEntityTooLarge,"Shopify webhook body is too large")}
	signature:=c.Request().Header.Get("X-Shopify-Hmac-Sha256")
	if !shopifysync.VerifyWebhook(body,signature,a.shopify.WebhookSecret){return echo.NewHTTPError(http.StatusUnauthorized,"invalid Shopify webhook signature")}
	err=a.shopify.Webhook(c.Request().Context(),body,signature,c.Request().Header.Get("X-Shopify-Topic"),c.Request().Header.Get("X-Shopify-Webhook-Id"))
	if err!=nil { a.log.Printf("Shopify webhook processing failed (%T); request will be retried",err);return echo.NewHTTPError(http.StatusInternalServerError,"Shopify webhook processing failed and will be retried") }
	return c.NoContent(http.StatusAccepted)
}

func (a *App) StartShopifyImport(c *echo.Context) error {
	if a.shopify==nil{return echo.NewHTTPError(http.StatusNotFound,"Shopify integration is disabled")}
	id,err:=a.shopify.StartImport();if err!=nil{return echo.NewHTTPError(http.StatusConflict,err.Error())}
	return c.JSON(http.StatusAccepted,okResp{map[string]string{"id":id,"status":"running"}})
}

func (a *App) GetShopifyImport(c *echo.Context) error {
	if a.shopify==nil{return echo.NewHTTPError(http.StatusNotFound,"Shopify integration is disabled")}
	run,err:=a.shopify.GetImportRun(c.Request().Context(),c.Param("id"));if err!=nil{return echo.NewHTTPError(http.StatusNotFound,"Shopify import run not found")}
	return c.JSON(http.StatusOK,okResp{run})
}

func (a *App) ReconcileShopify(c *echo.Context) error {
	return a.StartShopifyImport(c)
}

