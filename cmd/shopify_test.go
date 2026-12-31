package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	shopifysync "github.com/knadh/listmonk/internal/shopify"
	"github.com/labstack/echo/v5"
)

func TestShopifyOperatorEndpointRequiresAuthenticatedUser(t *testing.T) {
	a:=&App{shopify:&shopifysync.Syncer{Client:&shopifysync.Client{ClientID:"client",ClientSecret:"secret"}}}
	e:=echo.New()
	e.POST("/shopify/import",func(c *echo.Context)error{return c.NoContent(http.StatusAccepted)},a.ShopifyEndpointAuth)
	req:=httptest.NewRequest(http.MethodPost,"/shopify/import",nil);rec:=httptest.NewRecorder();e.ServeHTTP(rec,req)
	if rec.Code!=http.StatusUnauthorized{t.Fatalf("status=%d, want %d",rec.Code,http.StatusUnauthorized)}
}
