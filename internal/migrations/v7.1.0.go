package migrations

import (
	"log"

	"github.com/jmoiron/sqlx"
	"github.com/knadh/koanf/v2"
	"github.com/knadh/stuffbin"
)

func V7_1_0(db *sqlx.DB, _ stuffbin.FileSystem, _ *koanf.Koanf, _ *log.Logger) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS shopify_customers (
			shopify_id TEXT PRIMARY KEY,
			subscriber_id INTEGER NOT NULL REFERENCES subscribers(id) ON DELETE CASCADE,
			consent_state TEXT NOT NULL DEFAULT 'unknown' CHECK (consent_state IN ('unknown','pending','subscribed','unsubscribed')),
			consent_updated_at TIMESTAMPTZ,
			customer_updated_at TIMESTAMPTZ,
			reverse_synced_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_shopify_customers_subscriber ON shopify_customers(subscriber_id);
		CREATE INDEX IF NOT EXISTS idx_shopify_customers_reverse_sync ON shopify_customers(reverse_synced_at);
		CREATE TABLE IF NOT EXISTS shopify_consent_history (
			id BIGSERIAL PRIMARY KEY,
			shopify_id TEXT NOT NULL REFERENCES shopify_customers(shopify_id) ON DELETE CASCADE,
			consent_state TEXT NOT NULL CHECK (consent_state IN ('unknown','pending','subscribed','unsubscribed')),
			consent_updated_at TIMESTAMPTZ,
			customer_updated_at TIMESTAMPTZ,
			source TEXT NOT NULL,
			recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX IF NOT EXISTS idx_shopify_consent_history_customer ON shopify_consent_history(shopify_id,recorded_at);
		CREATE TABLE IF NOT EXISTS shopify_webhook_deliveries (
			delivery_id TEXT PRIMARY KEY,
			topic TEXT NOT NULL,
			received_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE TABLE IF NOT EXISTS shopify_import_runs (
			id UUID PRIMARY KEY,
			status TEXT NOT NULL CHECK (status IN ('running','finished','failed')),
			processed INTEGER NOT NULL DEFAULT 0,
			subscribed INTEGER NOT NULL DEFAULT 0,
			unsubscribed INTEGER NOT NULL DEFAULT 0,
			failed INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			finished_at TIMESTAMPTZ
		);
		CREATE TABLE IF NOT EXISTS shopify_integration_settings (
			singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
			list_id INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
			shop TEXT NOT NULL DEFAULT '',
			oauth_state TEXT NOT NULL DEFAULT '',
			oauth_state_expires_at TIMESTAMPTZ,
			access_token TEXT NOT NULL DEFAULT '',
			refresh_token TEXT NOT NULL DEFAULT '',
			token_expires_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
	`)
	return err
}
