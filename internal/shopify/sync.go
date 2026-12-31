package shopify

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// Syncer is the durable boundary between Shopify and Listmonk. The selected
// Listmonk list is the integration's only mailing audience.
type Syncer struct {
	DB *sqlx.DB
	Client *Client
	ListID int
	WebhookSecret string
	WebhookURL string
	Log *log.Logger
	mu sync.Mutex
	importMu sync.Mutex
	Context context.Context
}

type ImportRun struct {
	ID string `db:"id" json:"id"`
	Status string `db:"status" json:"status"`
	Processed int `db:"processed" json:"processed"`
	Subscribed int `db:"subscribed" json:"subscribed"`
	Unsubscribed int `db:"unsubscribed" json:"unsubscribed"`
	Failed int `db:"failed" json:"failed"`
	LastError string `db:"last_error" json:"last_error"`
	StartedAt time.Time `db:"started_at" json:"started_at"`
	FinishedAt sql.NullTime `db:"finished_at" json:"finished_at"`
}

// WebhookCustomer is the customer shape sent by Shopify customer webhooks.
type WebhookCustomer struct {
	ID int64 `json:"id"`
	CustomerID int64 `json:"customer_id"`
	Email string `json:"email"`
	EmailAddress string `json:"email_address"`
	FirstName string `json:"first_name"`
	LastName string `json:"last_name"`
	UpdatedAt time.Time `json:"updated_at"`
	EmailMarketingConsent struct {
		State string `json:"state"`
		OptInLevel string `json:"opt_in_level"`
		ConsentUpdatedAt time.Time `json:"consent_updated_at"`
	} `json:"email_marketing_consent"`
}

func decodeWebhookCustomer(body []byte) (WebhookCustomer, error) {
	var customer WebhookCustomer
	if err := json.Unmarshal(body, &customer); err != nil {
		return WebhookCustomer{}, fmt.Errorf("decode Shopify customer webhook: %w", err)
	}
	if customer.ID == 0 && customer.CustomerID == 0 {
		var nested struct { Customer WebhookCustomer `json:"customer"` }
		if err := json.Unmarshal(body, &nested); err != nil {
			return WebhookCustomer{}, fmt.Errorf("decode nested Shopify customer webhook: %w", err)
		}
		customer = nested.Customer
	}
	if customer.ID == 0 {
		customer.ID = customer.CustomerID
	}
	if customer.Email == "" {
		customer.Email = customer.EmailAddress
	}
	if customer.ID <= 0 {
		return WebhookCustomer{}, errors.New("Shopify webhook has no customer ID")
	}
	return customer, nil
}

// Initialize creates and persists the private Shopify audience list if it
// does not already exist. Operators never need to provide a Listmonk list ID.
func (s *Syncer) Initialize(ctx context.Context) error {
	if s.DB==nil{return errors.New("Shopify database is required")}
	tx,err:=s.DB.BeginTxx(ctx,nil);if err!=nil{return err};defer tx.Rollback()
	if _,err=tx.ExecContext(ctx,`SELECT pg_advisory_xact_lock(hashtextextended('listmonk-shopify-integration',0))`);err!=nil{return err}
	var id int
	err=tx.GetContext(ctx,&id,`SELECT list_id FROM shopify_integration_settings WHERE singleton=TRUE FOR UPDATE`)
	if errors.Is(err,sql.ErrNoRows) {
		u,ue:=uuid.NewV4();if ue!=nil{return ue}
		err=tx.GetContext(ctx,&id,`INSERT INTO lists(uuid,name,type,optin,status,tags,description) VALUES($1,'Shopify customers','private','single','active',$2,'Customer audience managed by Shopify synchronisation') RETURNING id`,u.String(),pq.StringArray{"shopify","integration"})
		if err!=nil{return err}
		if _,err=tx.ExecContext(ctx,`INSERT INTO shopify_integration_settings(singleton,list_id) VALUES(TRUE,$1)`,id);err!=nil{return err}
	} else if err!=nil{return err}
	if err=tx.Commit();err!=nil{return err}
	s.ListID=id
	var shop, access, refresh string; var expires sql.NullTime
	if err=s.DB.QueryRowxContext(ctx,`SELECT shop,access_token,refresh_token,token_expires_at FROM shopify_integration_settings WHERE singleton=TRUE`).Scan(&shop,&access,&refresh,&expires);err!=nil{return err}
	s.Client.Shop=shop;s.Client.DB=s.DB;s.Client.token=access;s.Client.refreshToken=refresh;if expires.Valid{s.Client.tokenExpiresAt=expires.Time}
	if _,err=s.DB.ExecContext(ctx,`UPDATE shopify_import_runs SET status='failed',last_error='application restarted during import',finished_at=NOW() WHERE status='running'`);err!=nil{return err}
	return nil
}

// Webhook verifies and applies a Shopify customer event. It returns an error
// for transient database failures so Shopify retries delivery.
func (s *Syncer) Webhook(ctx context.Context, body []byte, signature, topic, deliveryID string) error {
	if !VerifyWebhook(body, signature, s.WebhookSecret) { return errors.New("invalid Shopify webhook signature") }
	if deliveryID == "" { sum:=sha256.Sum256(append([]byte(topic+"\x00"),body...)); deliveryID=hex.EncodeToString(sum[:]) }
	var duplicate bool
	if err:=s.DB.GetContext(ctx,&duplicate,`SELECT EXISTS(SELECT 1 FROM shopify_webhook_deliveries WHERE delivery_id=$1)`,deliveryID);err!=nil{return err}
	if duplicate{return nil}
	if topic == "customers/redact" || topic == "customers/delete" { return s.redact(ctx,body,deliveryID,topic) }
	if topic != "customers/create" && topic != "customers/update" && topic != "customers_email_marketing_consent/update" { return fmt.Errorf("unsupported Shopify webhook topic") }
	customer, err := decodeWebhookCustomer(body)
	if err != nil { return err }
	if err:=s.applyCustomer(ctx,customer,"webhook:"+topic); err!=nil{return err}
	_,err:=s.DB.ExecContext(ctx,`INSERT INTO shopify_webhook_deliveries(delivery_id,topic) VALUES($1,$2) ON CONFLICT DO NOTHING`,deliveryID,topic)
	return err
}

// Import imports every customer using Shopify cursor pagination and persists a
// row-level result for the caller. Re-running is safe and never revives a local
// unsubscribe unless Shopify has a strictly newer explicit opt-in timestamp.
func (s *Syncer) Import(ctx context.Context, visit func(Customer, error)) error {
	if s.Client==nil { return errors.New("Shopify client is not configured") }
	s.importMu.Lock();defer s.importMu.Unlock()
	var first error
	err:=s.Client.Customers(ctx,func(c Customer)error{
		err:=s.applyCustomer(ctx,WebhookCustomer{ID:customerNumericID(c.ID),Email:c.Email,FirstName:c.FirstName,LastName:c.LastName,UpdatedAt:c.UpdatedAt,EmailMarketingConsent:consentPayload(c.Consent,c.ConsentOptInLevel,c.ConsentUpdatedAt)},"import")
		if visit!=nil { visit(c,err) }
		if err!=nil && first==nil { first=err }
		return nil
	})
	if err!=nil{return err};return first
}

// StartImport launches a tracked import in the background. Only one explicit
// import or reconciliation pass may run at a time.
func (s *Syncer) StartImport() (string,error) {
	if !s.importMu.TryLock(){return "",errors.New("a Shopify import or reconciliation is already running")}
	u,err:=uuid.NewV4();if err!=nil{s.importMu.Unlock();return "",err}
	id:=u.String()
	if _,err=s.DB.Exec(`INSERT INTO shopify_import_runs(id,status) VALUES($1,'running')`,id);err!=nil{s.importMu.Unlock();return "",err}
	ctx:=s.Context;if ctx==nil{ctx=context.Background()}
	go func(){
		defer s.importMu.Unlock()
		var runErr error
		if s.Client==nil {runErr=errors.New("Shopify client is not configured")} else {
				runErr=s.Client.Customers(ctx,func(c Customer)error{
				err:=s.applyCustomer(ctx,WebhookCustomer{ID:customerNumericID(c.ID),Email:c.Email,FirstName:c.FirstName,LastName:c.LastName,UpdatedAt:c.UpdatedAt,EmailMarketingConsent:consentPayload(c.Consent,c.ConsentOptInLevel,c.ConsentUpdatedAt)},"import")
				counter:=""
				if HasExplicitEmailOptIn(string(c.Consent),c.ConsentOptInLevel,c.ConsentUpdatedAt) { counter="subscribed" } else if c.Consent==ConsentUnsubscribed { counter="unsubscribed" }
					if err!=nil {_,_=s.DB.Exec(`UPDATE shopify_import_runs SET processed=processed+1,failed=failed+1,last_error='one or more customer records failed' WHERE id=$1`,id)} else if counter!="" {_,_=s.DB.Exec(`UPDATE shopify_import_runs SET processed=processed+1,`+counter+`=`+counter+`+1 WHERE id=$1`,id)} else {_,_=s.DB.Exec(`UPDATE shopify_import_runs SET processed=processed+1 WHERE id=$1`,id)}
				return nil // Per-customer failures are recorded and do not stop pagination.
			})
		}
		if runErr==nil { runErr=s.SyncUnsubscribes(ctx) }
		status:="finished";last:="";if runErr!=nil{status="failed";last="Shopify request or pagination failed"}
		_,_=s.DB.Exec(`UPDATE shopify_import_runs SET status=$2,last_error=CASE WHEN $3='' THEN last_error ELSE $3 END,finished_at=NOW() WHERE id=$1`,id,status,last)
	}()
	return id,nil
}

func (s *Syncer) GetImportRun(ctx context.Context,id string)(ImportRun,error){
	var run ImportRun
	err:=s.DB.GetContext(ctx,&run,`SELECT * FROM shopify_import_runs WHERE id=$1::UUID`,id)
	return run,err
}

// Reconcile performs a complete Shopify customer pass, then pushes pending
// Listmonk unsubscriptions to Shopify. Import and reconciliation share the
// same idempotent consent application path.
func (s *Syncer) Reconcile(ctx context.Context) error {
	if err:=s.Import(ctx,nil);err!=nil{return err}
	return s.SyncUnsubscribes(ctx)
}

// SyncUnsubscribes retries Listmonk opt-outs until Shopify accepts them. It
// never creates a Shopify opt-in, even when a Listmonk record is subscribed.
func (s *Syncer) SyncUnsubscribes(ctx context.Context) error {
	if s.Client==nil{return errors.New("Shopify client is not configured")}
	s.mu.Lock();defer s.mu.Unlock()
	rows,err:=s.DB.QueryxContext(ctx,`SELECT sc.shopify_id, sl.updated_at FROM shopify_customers sc JOIN subscriber_lists sl ON sl.subscriber_id=sc.subscriber_id AND sl.list_id=$1 WHERE sl.status='unsubscribed' AND (sc.reverse_synced_at IS NULL OR sc.reverse_synced_at < sl.updated_at) ORDER BY sl.updated_at LIMIT 100`,s.ListID)
	if err!=nil{return err};defer rows.Close()
	type pending struct{id string;at time.Time};var batch []pending
	for rows.Next(){var p pending;if err:=rows.Scan(&p.id,&p.at);err!=nil{return err};batch=append(batch,p)}
	if err:=rows.Err();err!=nil{return err}
	var first error
	for _,p:=range batch {
		if err:=s.Client.Unsubscribe(ctx,p.id,p.at);err!=nil { if first==nil{first=errors.New("Shopify unsubscribe request failed")};if s.Log!=nil{s.Log.Printf("Shopify unsubscribe sync failed; retry pending (%T)",err)};continue }
		if _,err:=s.DB.ExecContext(ctx,`UPDATE shopify_customers SET reverse_synced_at=$2 WHERE shopify_id=$1`,p.id,p.at);err!=nil { if first==nil{first=err} }
	}
	return first
}

// Run periodically reconciles missed webhooks and retries reverse-sync work.
func (s *Syncer) Run(ctx context.Context, interval time.Duration) {
	if interval<=0{interval=15*time.Minute}
	for { if s.Client!=nil&&s.Client.Shop!=""&&s.WebhookURL!=""{if err:=s.Client.RegisterWebhooks(ctx,s.WebhookURL);err!=nil&&s.Log!=nil{s.Log.Printf("Shopify webhook registration failed; retrying on next interval (%T)",err)}};if err:=s.Reconcile(ctx);err!=nil && s.Log!=nil{s.Log.Printf("Shopify reconciliation failed; retrying on next interval (%T)",err)};t:=time.NewTimer(interval);select{case <-ctx.Done():t.Stop();return;case <-t.C:} }
}

func consentPayload(c Consent, level string, at time.Time) (out struct{State string `json:"state"`; OptInLevel string `json:"opt_in_level"`; ConsentUpdatedAt time.Time `json:"consent_updated_at"`}) {
	out.State=strings.ToUpper(string(c)); out.OptInLevel=level; out.ConsentUpdatedAt=at; return
}
func customerNumericID(gid string) int64 { var id int64; _,_=fmt.Sscanf(gid,"gid://shopify/Customer/%d",&id); return id }

func resolveSubscriptionStatus(state Consent, optInLevel string, consentAt time.Time, localStatus string, localUpdated time.Time, hasLocal bool) string {
	status := "unconfirmed"
	if state == ConsentUnsubscribed || (hasLocal && localStatus == "unsubscribed") {
		status = "unsubscribed"
	}
	if HasExplicitEmailOptIn(string(state), optInLevel, consentAt) && (!hasLocal || localStatus != "unsubscribed" || consentAt.After(localUpdated)) {
		status = "confirmed"
	}
	return status
}

func (s *Syncer) applyCustomer(ctx context.Context, c WebhookCustomer, source string) error {
	if s.DB==nil || s.ListID<1 { return errors.New("Shopify database and target list are required") }
	if c.ID<1{return errors.New("Shopify customer ID is required")}
	email:=strings.TrimSpace(strings.ToLower(c.Email)); if email=="" { return nil }
	if _,err:=mail.ParseAddress(email);err!=nil{return nil}
	shopID:=fmt.Sprintf("gid://shopify/Customer/%d",c.ID)
	state:=ParseConsent(c.EmailMarketingConsent.State)
	consentAt:=c.EmailMarketingConsent.ConsentUpdatedAt
	name:=strings.TrimSpace(c.FirstName+" "+c.LastName)
	tx,err:=s.DB.BeginTxx(ctx,&sql.TxOptions{});if err!=nil{return err};defer tx.Rollback()
	if _,err=tx.ExecContext(ctx,`SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,shopID);err!=nil{return err}
	if _,err=tx.ExecContext(ctx,`SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,`email:`+email);err!=nil{return err}
	var prior struct { CustomerAt sql.NullTime `db:"customer_updated_at"`; ConsentAt sql.NullTime `db:"consent_updated_at"`; State sql.NullString `db:"consent_state"` }
	err=tx.GetContext(ctx,&prior,`SELECT customer_updated_at,consent_updated_at,consent_state FROM shopify_customers WHERE shopify_id=$1 FOR UPDATE`,shopID)
	if err!=nil && !errors.Is(err,sql.ErrNoRows){return err}
	if err==nil && !c.UpdatedAt.IsZero() && prior.CustomerAt.Valid && c.UpdatedAt.Before(prior.CustomerAt.Time) { return tx.Commit() }
	if err==nil && !consentAt.IsZero() && prior.ConsentAt.Valid && consentAt.Before(prior.ConsentAt.Time) {
		// The profile event may be newer even when its consent snapshot is old.
		// Keep newer consent evidence while still accepting the name/email update.
		state=Consent(prior.State.String)
		consentAt=prior.ConsentAt.Time
	}
	var subID int64
	err=tx.GetContext(ctx,&subID,`SELECT subscriber_id FROM shopify_customers WHERE shopify_id=$1`,shopID)
	if errors.Is(err,sql.ErrNoRows) {
		err=tx.GetContext(ctx,&subID,`SELECT id FROM subscribers WHERE lower(email)=lower($1) FOR UPDATE`,email)
	}
	if err!=nil && !errors.Is(err,sql.ErrNoRows){return err}
	if errors.Is(err,sql.ErrNoRows) {
		u,ue:=uuid.NewV4();if ue!=nil{return ue}
		if err=tx.GetContext(ctx,&subID,`INSERT INTO subscribers(uuid,email,name,attribs) VALUES($1,$2,$3,jsonb_build_object('shopify_customer_id',$4::text)) RETURNING id`,u.String(),email,name,shopID);err!=nil{return err}
	} else {
		if _,err=tx.ExecContext(ctx,`UPDATE subscribers SET email=$2,name=CASE WHEN $3='' THEN name ELSE $3 END,attribs=attribs||jsonb_build_object('shopify_customer_id',$4::text),updated_at=NOW() WHERE id=$1`,subID,email,name,shopID);err!=nil{return err}
	}
	var localStatus string; var localUpdated time.Time
	err=tx.QueryRowxContext(ctx,`SELECT status,updated_at FROM subscriber_lists WHERE subscriber_id=$1 AND list_id=$2 FOR UPDATE`,subID,s.ListID).Scan(&localStatus,&localUpdated)
	if err!=nil && !errors.Is(err,sql.ErrNoRows){return err}
	status:=resolveSubscriptionStatus(state,c.EmailMarketingConsent.OptInLevel,consentAt,localStatus,localUpdated,!errors.Is(err,sql.ErrNoRows))
	if _,err=tx.ExecContext(ctx,`INSERT INTO subscriber_lists(subscriber_id,list_id,status) VALUES($1,$2,$3::subscription_status) ON CONFLICT(subscriber_id,list_id) DO UPDATE SET status=EXCLUDED.status,updated_at=CASE WHEN subscriber_lists.status IS DISTINCT FROM EXCLUDED.status THEN NOW() ELSE subscriber_lists.updated_at END`,subID,s.ListID,status);err!=nil{return err}
	if _,err=tx.ExecContext(ctx,`INSERT INTO shopify_customers(shopify_id,subscriber_id,consent_state,consent_updated_at,customer_updated_at,reverse_synced_at) VALUES($1,$2,$3,$4,$5,CASE WHEN $3='unsubscribed' THEN NOW() ELSE NULL END) ON CONFLICT(shopify_id) DO UPDATE SET subscriber_id=EXCLUDED.subscriber_id,consent_state=EXCLUDED.consent_state,consent_updated_at=EXCLUDED.consent_updated_at,customer_updated_at=GREATEST(shopify_customers.customer_updated_at,EXCLUDED.customer_updated_at),reverse_synced_at=CASE WHEN EXCLUDED.consent_state='unsubscribed' THEN NOW() ELSE shopify_customers.reverse_synced_at END`,shopID,subID,string(state),nullTime(consentAt),nullTime(c.UpdatedAt));err!=nil{return err}
	if !prior.State.Valid || prior.State.String!=string(state) || !sameTimestamp(prior.ConsentAt,consentAt) {
		if _,err=tx.ExecContext(ctx,`INSERT INTO shopify_consent_history(shopify_id,consent_state,consent_updated_at,customer_updated_at,source) VALUES($1,$2,$3,$4,$5)`,shopID,string(state),nullTime(consentAt),nullTime(c.UpdatedAt),source);err!=nil{return err}
	}
	return tx.Commit()
}

func sameTimestamp(old sql.NullTime, current time.Time) bool { if !old.Valid{return current.IsZero()};return !current.IsZero()&&old.Time.Equal(current) }

func nullTime(t time.Time) any { if t.IsZero(){return nil};return t }

func (s *Syncer) redact(ctx context.Context,body []byte,delivery,topic string)error{
	var req struct{ID int64 `json:"id"`;CustomerID int64 `json:"customer_id"`;Customer struct{ID int64 `json:"id"`} `json:"customer"`};if err:=json.Unmarshal(body,&req);err!=nil{return err};if req.ID==0{req.ID=req.CustomerID};if req.ID==0{req.ID=req.Customer.ID};if req.ID<=0{return errors.New("Shopify erasure webhook has no customer ID")}
	tx,err:=s.DB.BeginTxx(ctx,nil);if err!=nil{return err};defer tx.Rollback()
	var subID int64;err=tx.GetContext(ctx,&subID,`SELECT subscriber_id FROM shopify_customers WHERE shopify_id=$1 FOR UPDATE`,fmt.Sprintf("gid://shopify/Customer/%d",req.ID))
	if err!=nil&&!errors.Is(err,sql.ErrNoRows){return err};if err==nil { if _,err=tx.ExecContext(ctx,`DELETE FROM subscribers WHERE id=$1`,subID);err!=nil{return err} }
	if _,err=tx.ExecContext(ctx,`DELETE FROM shopify_customers WHERE shopify_id=$1`,fmt.Sprintf("gid://shopify/Customer/%d",req.ID));err!=nil{return err}
	if _,err=tx.ExecContext(ctx,`INSERT INTO shopify_webhook_deliveries(delivery_id,topic) VALUES($1,$2) ON CONFLICT DO NOTHING`,delivery,topic);err!=nil{return err}
	return tx.Commit()
}
