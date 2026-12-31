+++
title = "Shopify integration"
description = "Synchronise Shopify customer profiles and email marketing consent with Listmonk."
+++

# Shopify integration

Listmonk imports Shopify customer profiles, receives customer and email marketing consent webhooks, sends Listmonk unsubscribes back to Shopify, and periodically reconciles both systems. It uses Shopify's versioned Admin GraphQL API and Listmonk's PostgreSQL database.

This integration uses Shopify's **authorization code grant**. A merchant installs and authorizes the app once; Listmonk then stores and refreshes the offline access token for background synchronization.

## Create and install the Shopify app

Create a new custom app in the Dev Dashboard. New custom apps can no longer be created from the Shopify admin.

1. Open the [Shopify Dev Dashboard](https://dev.shopify.com/dashboard), choose **Apps**, then **Create app**.
2. Choose **Start from Dev Dashboard**, enter a name such as **Listmonk**, and create the app.
3. Open **Versions** and create a version. Set **App URL** to `https://mail.example.com/shopify/auth/start` (replace the host with your public Listmonk URL). Set **Allowed redirection URL(s)** to exactly `https://mail.example.com/shopify/auth/callback`. Shopify must be able to reach both URLs over HTTPS.
4. In the version's **Scopes** field, enter `read_customers,write_customers`. These permit customer profile reads and the explicit unsubscribe update. Set **Webhooks API version** to `2026-10`, then release the version.
5. In **Settings > Access requests > Protected customer data access**, choose **Manage** and request **Customer data** plus the **Email**, **First name**, and **Last name** fields. These fields are required to import the email address and customer name. Custom apps request this access in the Dev Dashboard; Shopify grants it without a public app review. New custom apps need this access before customer API data is available.
6. Sign in to Listmonk as an operator, then open the app's **Install** action, select the store, review the requested scopes, and install it. Listmonk completes the authorization code flow through the callback above. Keep the same browser session through the Shopify redirect.
7. Open **Settings > Credentials** and copy the app's **Client ID** and **Client secret**. These are string values, not file paths. The client secret verifies both OAuth callbacks and Shopify webhook signatures; Shopify does not issue a separate endpoint secret for this integration.

Shopify documentation: [create an app in the Dev Dashboard](https://shopify.dev/docs/apps/build/dev-dashboard/create-apps-using-dev-dashboard), [protected customer data](https://shopify.dev/docs/apps/launch/protected-customer-data), and [app credentials](https://shopify.dev/docs/apps/build/authentication-authorization/manage-credentials).

## Configure the Docker deployment

Set these environment variables on the Listmonk service/container. The checked-in Compose file maps the host variables into Listmonk's configuration; no Listmonk YAML file or Shopify endpoint-secret setting is needed.

```dotenv
LISTMONK_SHOPIFY_ENABLED=true
LISTMONK_SHOPIFY_CLIENT_ID=your-dev-dashboard-client-id
LISTMONK_SHOPIFY_CLIENT_SECRET=your-dev-dashboard-client-secret
LISTMONK_SHOPIFY_API_VERSION=2026-10
LISTMONK_SHOPIFY_RECONCILE_INTERVAL_MINUTES=15
```

Use the store's `.myshopify.com` hostname, without `https://` or a path. Put the values in your deployment platform's secret/environment settings or an untracked, access-restricted Compose `.env` file. Compose `.env` values are inputs to the Compose file and are not baked into the image. Do not commit the credentials. Restart/recreate Listmonk after setting them.

The integration creates and persists its private Listmonk list named **Shopify customers** on startup. No list ID is required. All Listmonk OAuth, webhook, import, and reconciliation endpoints are under `/shopify`. Shopify redirects the merchant to `/shopify/auth/callback` after authorization. Listmonk exchanges the returned authorization code for an expiring offline token and securely persists the token and refresh token for background work.

For a non-Docker deployment, the same settings can be supplied as `LISTMONK_integrations__shopify__*` environment variables or in Listmonk's normal TOML config. The sample TOML config leaves the integration disabled by default.

## Shopify webhook registration

After the merchant authorizes the app, Listmonk registers the customer create, update, consent-update, and delete subscriptions through Shopify's GraphQL API, pointing to `https://<listmonk-host>/shopify/webhook`.

Shopify does not allow the `customers/redact` compliance topic to be created through the Admin GraphQL API. Configure it as an app-specific compliance webhook in the Shopify app configuration and release that configuration. For example, in `shopify.app.toml`:

```toml
[webhooks]
api_version = "2026-10"

[[webhooks.subscriptions]]
compliance_topics = ["customers/redact"]
uri = "https://<listmonk-host>/shopify/webhook"
```

The endpoint verifies Shopify's `X-Shopify-Hmac-Sha256` header over the raw request body using the app's **Client secret**. It also uses Shopify's topic and delivery ID headers. Do not use a secret generated by another webhook tool or store-notification screen. The endpoint accepts HTTPS POST deliveries at `/shopify/webhook` and is separate from Listmonk's `/api` and admin authentication routes.

Shopify documents [webhook subscriptions](https://shopify.dev/docs/apps/build/webhooks/subscribe).

## Import, status, and reconciliation

Apply the Listmonk database upgrade before enabling the integration:

```sh
listmonk --upgrade
```

The initial import starts automatically after successful authorization. The background worker periodically reconciles customers and retries pending Listmonk-to-Shopify unsubscriptions (15 minutes by default). Import status and reconciliation controls are available under `/shopify` to authenticated Listmonk operators.

## Consent and data handling

* Shopify customer ID, email, first and last name, consent state, consent timestamp, and customer update timestamp are stored in the Shopify mapping table. The customer's name and Shopify ID are also stored in Listmonk subscriber data.
* A Listmonk subscription is confirmed only when Shopify reports `SUBSCRIBED`, provides a consent timestamp, and reports a known opt-in method (`SINGLE_OPT_IN` or `CONFIRMED_OPT_IN`). Unknown, missing, pending, invalid, or not-subscribed consent remains unconfirmed and cannot receive campaigns.
* Imports preserve a Listmonk unsubscribe unless Shopify has a strictly newer explicit opt-in timestamp. Customer and consent timestamps protect against older webhook deliveries.
* A Listmonk unsubscribe is sent to Shopify as `UNSUBSCRIBED`. A Listmonk subscribed state never sends a Shopify opt-in. Failed writes remain pending and are retried by reconciliation.
* Duplicate webhook delivery IDs are ignored. Customer updates are transactional and protected by database advisory locks. `customers/delete` and `customers/redact` erase the mapped Listmonk subscriber and mapping.

## Failures and troubleshooting

* Shopify rate limits, network errors, and server errors are retried with exponential backoff. Import runs continue after individual customer failures and record aggregate progress; status does not expose customer details.
* Webhook persistence failures return HTTP 500 so Shopify can retry. Duplicate delivery IDs are idempotent. Invalid signatures return HTTP 401.
* Shopify `401` or `403`: confirm the app is installed on the configured store, the shop hostname and credentials match, the released app version includes `write_customers`, and protected customer data access includes customer data, email, first name, and last name.
* Null or missing email/name fields: confirm protected customer data access was requested and granted for those fields. A customer without a valid email cannot be imported as a Listmonk subscriber.
* Import database errors: confirm the v7.1.0 migration has been applied and that Listmonk can create its managed private list.
* Failed reverse unsubscribes stay pending and are retried by the worker. `POST /shopify/reconcile` also retries them.
* Webhook deliveries and import runs are recorded durably. Shopify's app webhook logs show delivery attempts and response codes; Listmonk logs report processing failures without customer data or credentials.

Shopify recommends reviewing the Admin API version and webhook API version each quarter and advancing them to a supported stable version after compatibility checks.

