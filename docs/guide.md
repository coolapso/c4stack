# Guide

Recipes for the common changes to a C4Stack app. They start from the app `c4stack new`
generates: `main.go` wires modules, `routes.go` mounts routes, `layout.go` and
`pages.templ` hold the design. After editing a `.templ` file, run `task templ:generate`.
After adding a migration, run `task db:migrate`.

The account pages live under `/account` by default: settings at `/account/settings`,
deletion at `/account/delete`, API keys at `/account/api-keys` and credits at
`/account/credits`. The app's own signed-in pages go beside them, in the `/account`
group in `routes.go`. Every one of these paths can move; see "Move or replace an account
page".

`examples/textlab` in this repository is a complete app that uses every module.

## Add a signed-in page

Put the route in the `/account` group, which uses `accts.RequireSignIn`. Signed-in
routes then get CSRF checks, a valid session and the account. Read the account with
`accounts.Current`.

```go
// routes.go
account := r.Group("/account", accts.RequireSignIn)
account.GET("/notes", func(c *gin.Context) {
	layout.Render(c, http.StatusOK, "Notes", notesPage(c, accounts.Current(c).Email))
})
```

```templ
// pages.templ
templ notesPage(c *gin.Context, email string) {
	<div class="page-header">
		<h1>Notes</h1>
		<p class="lead">Signed in as { email }.</p>
	</div>
	<form class="stack" method="post" action="/account/notes">
		@ui.CSRFField(c)
		<div class="field">
			<label for="note">Note</label>
			<input id="note" name="body" required/>
		</div>
		<button class="btn primary">Save</button>
	</form>
}
```

Every form that changes something includes `@ui.CSRFField(c)`. HTMX requests send the
token on their own. To show the page in the navigation, add a `ui.Link` to `Nav` in
`layout.go`.

### A public form

Routes without sign-in that take form posts use `web.CSRF`:

```go
r.POST("/contact", web.CSRF, contact)
```

API routes and webhooks use neither `web.CSRF` nor `RequireSignIn`.

## Add an app table cleaned on account deletion

Add a migration to `migrations/`, numbered after the last one. Reference `accounts` with
`ON DELETE CASCADE`, so deleting an account deletes its rows:

```sql
-- migrations/001_notes.sql
CREATE TABLE notes (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id uuid NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    body text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
```

Query it through `a.DB()` with `database/sql`. Pass `c.Request.Context()`, not the Gin
context, to database calls.

```go
_, err := a.DB().ExecContext(c.Request.Context(), `
	INSERT INTO notes (account_id, body)
	VALUES ($1, $2)`, accounts.Current(c).ID, c.PostForm("body"),
)
```

When personal data cannot use a foreign key, remove it in an `OnDelete` hook. Hooks run
inside the transaction that deletes the account, so an error cancels the deletion:

```go
accts.OnDelete(func(ctx context.Context, tx *sql.Tx, accountID string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM newsletter_signups
		WHERE email = (SELECT primary_email FROM accounts WHERE id = $1)`, accountID)
	return err
})
```

Never change a migration file once it has been applied anywhere. Add a new one.

## Ask for something before an account is deleted

Optionally, an app can require things before an account can be deleted, such as that
the person closed their account on another of its services first. The delete page then
lists them, each with its state and what to do, and a recent sign-in last; it asks for
the list again every few seconds and offers the form once all are met. Without any, it
asks to confirm at once. A deletion checks them all again, in its own transaction:

```go
accts.RequireForDeletion(accounts.DeletionRequirement{
	Name: "Your account on notes.example.com is deleted",
	Check: func(ctx context.Context, tx *sql.Tx, accountID string) (accounts.RequirementState, error) {
		var gone sql.NullBool // answered by a worker that asks the other service
		err := tx.QueryRowContext(ctx, `
			SELECT gone
			FROM closing_checks
			WHERE account_id = $1 AND answered_at > now() - interval '2 minutes'`, accountID,
		).Scan(&gone)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return accounts.RequirementState{Status: accounts.RequirementChecking, Detail: "Asking notes.example.com."}, nil
		case err != nil:
			return accounts.RequirementState{}, err
		case !gone.Bool:
			return accounts.RequirementState{
				Detail: "Delete it there first, in its settings.",
				Action: "Open notes.example.com",
				URL:    "https://notes.example.com/settings",
			}, nil
		}
		return accounts.RequirementState{Status: accounts.RequirementMet}, nil
	},
})
```

While the page lists them, checks run in read-only transactions: one that asks another
system records the question with the app's own database handle, and a worker answers it.
`subscriptions` adds "No subscription renews".

## Enable API keys, credits, alerts or expiry

Each module needs its migrations in `main.go`, its constructor, and a `Mount` for its
page on a group of its own. List module migrations before the app's own.

```go
// main.go
Migrations: []app.Migrations{
	accounts.Migrations,
	apikeys.Migrations,
	credits.Migrations,
	alerts.Migrations,
	expiry.Migrations,
	{Namespace: "app", Files: migrations.Files},
},
```

**API keys**:

```go
keys, err := apikeys.New(a, apikeys.Config{Prefix: "acme"}) // keys look like acme_…
// routes.go
keys.Mount(account.Group("/api-keys"), layout)
api := r.Group("/api/v1", keys.RequireKey)
```

Users create, rename and revoke keys, and delete revoked ones.

**Credits** take purchases through a payment provider. Add `ACME_CREEM_API_KEY`,
`ACME_CREEM_WEBHOOK_SECRET` and `ACME_CREEM_PRODUCT_ID` to `config.go`. The product is a
one-time product with a custom price. If the live store has its own checkout domain, set
`CheckoutOrigin` to it; test keys always use Creem's domain.

```go
pay, err := creem.New(creem.Config{APIKey: cfg.CreemAPIKey, WebhookSecret: cfg.CreemWebhookSecret, ProductID: cfg.CreemProductID})
cr, err := credits.New(a, accts, credits.Config{
	Payments: pay,
	Policy:   credits.Policy{MinPurchaseCents: 500, MaxPurchaseCents: 50_000, FeeBasisPoints: 390, FeeFixedCents: 40},
})
// routes.go
cr.Mount(account.Group("/credits"), layout)
r.POST("/webhooks/payments", cr.Webhook)
```

Set the webhook URL in Creem to `https://<your host>/webhooks/payments`.

Without `Payments`, credits still work: the balance, the transactions and the app's
charges stay, the credits page says that buying credit is not available, and `Webhook`
answers 404. Use it while a payment provider reviews the site, or in a process that
only spends credit.

**Low-credit alerts** need credits and any `email.Sender`. Owners choose the amount, so
nobody is alerted until the app sets one:

```go
al, err := alerts.New(a, alerts.Config{Sender: mail, AppName: "Acme", CreditsURL: cfg.PublicURL + "/account/credits"})
// in a handler behind accounts.RequireSignIn
alreadyBelow, err := al.Set(c.Request.Context(), accounts.Current(c).ID, 500)
```

`Threshold` returns the amount for the form, 0 without an alert, and `TurnOff` removes
it. The module brings no page. When `alreadyBelow` is true, tell the owner that the
first alert waits until they add credit and the balance drops below the amount again.
`OnRun` receives every run's `Result`, for metrics.

**Expiry** needs credits and an email sender that reports delivery, an
`email.TrackingSender` such as the Scaleway adapter. Without one it refuses to start, so
credit never expires without a delivered warning. Warnings go only to an account's
primary address while one of its identities verifies it, and a custom `Message` cannot
send them elsewhere.

```go
mail, err := scaleway.New(scaleway.Config{SecretKey: cfg.ScalewaySecretKey, ProjectID: cfg.ScalewayProjectID, From: "noreply@acme.example", FromName: "Acme"})
_, err = expiry.New(a, cr, expiry.Config{
	Sender:     mail,
	Policy:     expiry.Policy{InactiveMonths: 12, NoticeDays: 30},
	AppName:    "Acme",
	CreditsURL: cfg.PublicURL + "/account/credits",
})
```

To record metrics, set `OnRun`. It receives every run's outcome, hourly or from the
`credits expire` command: warnings sent and failed, accounts and cents expired, other
failures, and whether another replica's run made it skip. Record them with the app's
own metrics library:

```go
OnRun: func(ctx context.Context, r expiry.Result, err error) {
	if err != nil {
		runs.Add(ctx, 1, outcome("failure"))
		return
	}
	if !r.Skipped {
		runs.Add(ctx, 1, outcome("success"))
		lastSuccess.Record(ctx, time.Now().Unix())
	}
	warnings.Add(ctx, int64(r.Warned), outcome("sent"))
	warnings.Add(ctx, int64(r.WarningsFailed), outcome("failed"))
	expired.Add(ctx, r.ExpiredCents)
},
```

## Sell credit on a marketplace

`credits/marketplace` sells credit on a provider's marketplace where AI agents buy it,
such as Creem's Agentic Marketplace. It needs credits and API keys. Create one-time Creem
products at fixed prices, one per pack, and price each at the credit plus your fee, so
both ways of buying cost the same. Add `credits/marketplace` migrations after the
credits ones, and generate a seal key: 32 random bytes from your secret store, such as
`ACME_MARKETPLACE_SEAL_KEY`.

```go
market, err := marketplace.New(a, accts, cr, marketplace.Config{
	Payments: pay, // the Creem adapter credits uses
	Products: []marketplace.Product{
		{ProviderID: "prod_10eur", CreditCents: 1000, PriceCents: 1083},
	},
	Keys:           keys,
	KeyName:        "Marketplace agent",
	KeyEnv:         "ACME_API_KEY",
	ClaimEnv:       "ACME_CLAIM_URL",
	ClaimURL:       cfg.PublicURL + "/account/claim",
	SealKey:        cfg.MarketplaceSealKey,
	InactiveMonths: 12,
})
// routes.go
market.Mount(account.Group("/claim"), layout)
r.POST("/webhooks/payments", market.Webhook) // in place of cr.Webhook
```

In Creem's dashboard, add `marketplace.grant.requested` to the store webhook's events,
opt the products into the marketplace, and fill in the listing. Its "How agents use your
key" declares `ACME_API_KEY` and `ACME_CLAIM_URL` as `envNames`, your API's base URL and
auth header, and a `check`: an endpoint that answers 2xx for a valid key without
charging, which Creem calls when it reviews the listing. Say on the listing that
unclaimed credit expires without warning after `InactiveMonths` of inactivity, and how
to claim; `DefaultEntitlement` tells the agent too.

The module moves credit, purchases and keys when an owner claims an account. If your
app keeps its own rows per account, such as a usage history, move them too:

```go
market.OnClaim(func(ctx context.Context, tx *sql.Tx, from, to string) error {
	_, err := tx.ExecContext(ctx, `UPDATE usage SET account_id = $2 WHERE account_id = $1`, from, to)
	return err
})
```

To record metrics, set `OnAnswer`, which reports each request's action, status and
whether it was a repeat, and `OnRun`, which reports each hourly run: sealed credentials
wiped, unclaimed accounts and cents expired, failures. An API that tells agents their
balance can add `Status`, which says whether the account is claimed and when unclaimed
credit expires; a process without selling constructs the module without `Payments` for
that.

## Sell subscriptions

`subscriptions` sells subscriptions through a payment provider that implements
`payments.Subscriber`, such as Creem's adapter. Make each recurring product at the
provider, with its price and billing period, and list them:

```go
// main.go: after accounts'.
subscriptions.Migrations,

// setup: creem.New(...) without a ProductID is enough when the app sells no credit.
subs, err := subscriptions.New(a, accts, subscriptions.Config{
	Payments:     pay,
	ProviderName: "Creem", // the billing link says it opens Creem's site
	Products: []subscriptions.Product{
		{ID: "plus-monthly", ProviderID: cfg.PlusMonthlyProduct, Name: "Plus, monthly", Group: "plan"},
		{ID: "plus-yearly", ProviderID: cfg.PlusYearlyProduct, Name: "Plus, yearly", Group: "plan"},
		{ID: "vaults", ProviderID: cfg.VaultsProduct, Name: "More vaults", MaxUnits: 10},
	},
})

// routes.go
subs.Mount(account.Group("/subscriptions"), layout) // and a panel on the settings page
r.POST("/webhooks/subscriptions", subs.Webhook)
pricing := account.Group("/plans", web.AllowCSP(subs.CheckoutCSP()))
```

Set a webhook in Creem to `https://<your host>/webhooks/subscriptions`. Creem gives
each webhook a secret of its own: an app that sells only subscriptions gives this one's
as `WebhookSecret`, and one that also sells credit, with a webhook for each, gives it as
`SubscriptionWebhookSecret` (`ACME_CREEM_SUBSCRIPTION_WEBHOOK_SECRET`).

A page sells with a form that posts `product`, and `units` or `target` when they
apply, to the subscriptions group, which sends the browser to the provider's
checkout; it comes back through `/started`, which starts the subscription at once. An
app that calls `subs.Checkout` itself calls `subs.Confirm` on its own success page. A plan's page changes it with a form to `/<id>/change` (`product`, `units`).
What a subscription gives an account is the app's: read `subs.List`, and decide from
each one's product, units and status, such as `active` and `canceling` until the
period ends, and `past_due` while the provider retries.

When what it gives lives somewhere else, such as allowances on another service, keep it
in step with `subs.OnChange`: the hook runs in the transaction that writes a
subscription's state, so record there which account to look at, in a table of your
own, and do the slow part from a job:

```go
subs.OnChange(func(ctx context.Context, tx *sql.Tx, s subscriptions.Subscription) error {
	if s.AccountID == "" {
		return nil // the account was deleted
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO allowance_checks (account_id, due_at) VALUES ($1, now())
		ON CONFLICT (account_id) DO UPDATE SET due_at = now()`, s.AccountID)
	return err
})
```

A crash between the two loses nothing: the row stays until the job has done its part.
An error from the hook rolls the write back, and the provider sends the event again.

Before a change, show what it costs: `subs.QuoteChange` takes the same request as
`Change` and says, when the provider quotes changes (`payments.ChangeQuoter`, as
Creem's adapter does), what is charged and refunded at once, tax included, and what the
subscription costs after. With Creem, a change between products with the same billing
period charges or refunds the difference for the time left; a change to another
billing period starts a new period, charged in full, and refunds the time left. A
change that should wait for the end of the period paid for, such as from yearly to
monthly, is the app's choice:

```go
ChangeAtPeriodEnd: func(from, to subscriptions.Product) bool {
	return strings.HasSuffix(from.ID, "-yearly") && strings.HasSuffix(to.ID, "-monthly")
},
```

Such a change is recorded (`Subscription.Pending`) and made in the last hour of the
period, before the provider renews it; a change to the product the subscription has
already drops it, and so does canceling. A refund the provider makes for a change the
module made isn't a review.

An offer applied at checkout, such as a launch discount, is a discount code at the
provider and `CheckoutDiscount`, which names the code for a product while the offer
lasts. A code applies to the products it lists at the provider, and lasts as the
provider says (Creem: once, a number of months, or forever), so an offer that differs by
billing period takes a code for each:

```go
end := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC) // before the codes expire at the provider
CheckoutDiscount: func(p subscriptions.Product) string {
	switch {
	case !time.Now().Before(end):
		return ""
	case strings.HasSuffix(p.ID, "-yearly"):
		return "LAUNCH30" // 30% off the first payment
	default:
		return "LAUNCH30M" // 30% off for 12 months
	}
},
```

The provider refuses a checkout with a code it doesn't have for the product; the module
then makes it again without the code, and warns, so a mistake costs the discount rather
than the sale.

## Add an API endpoint that debits credit idempotently

A client retries a request it is not sure went through, with the same `Idempotency-Key`
header. The retry must not charge twice, and the key must not buy a different request
for free. Keep a row per key in an app table with a hash of the request and the result,
and charge and record it in one `WithAccount`:

```sql
-- migrations/002_summaries.sql
CREATE TABLE summaries (
    account_id uuid NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    idempotency_key text NOT NULL,
    request_hash bytea NOT NULL,
    result jsonb NOT NULL,
    PRIMARY KEY (account_id, idempotency_key)
);
```

```go
api.POST("/summaries", func(c *gin.Context) {
	ctx, accountID := c.Request.Context(), apikeys.Current(c).AccountID
	key := c.GetHeader("Idempotency-Key")
	body, err := io.ReadAll(c.Request.Body)
	if key == "" || err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "idempotency_key_required"})
		return
	}
	hash := sha256.Sum256(body)
	result := summarise(body)
	err = cr.WithAccount(ctx, accountID, func(tx *credits.Tx) error {
		var storedHash, stored []byte
		err := tx.SQL().QueryRowContext(ctx, `
			SELECT request_hash, result
			FROM summaries
			WHERE account_id = $1 AND idempotency_key = $2`, accountID, key,
		).Scan(&storedHash, &stored)
		switch {
		case err == nil && !bytes.Equal(storedHash, hash[:]):
			return errKeyReused // the key belongs to another request
		case err == nil:
			return json.Unmarshal(stored, &result) // a retry: the stored result, no charge
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if err := tx.Debit(5, "summary:"+key, "Summary"); err != nil {
			return err
		}
		data, _ := json.Marshal(result)
		_, err = tx.SQL().ExecContext(ctx, `
			INSERT INTO summaries (account_id, idempotency_key, request_hash, result)
			VALUES ($1, $2, $3, $4)`, accountID, key, hash[:], data)
		return err
	})
	switch {
	case errors.Is(err, credits.ErrInsufficient):
		c.AbortWithStatusJSON(http.StatusPaymentRequired, gin.H{"error": "insufficient_credit"})
	case errors.Is(err, errKeyReused):
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "idempotency_key_reused"})
	case err != nil:
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "unavailable"})
	default:
		c.JSON(http.StatusOK, result)
	}
})
```

The account lock in `WithAccount` makes concurrent retries wait for each other. The
ledger's own reference check is a second line of defence: it never charges one key
twice, but only the app's table knows whether a retry is the same request.
`examples/textlab` does this in `analyse`.

Charge before the work when the work is cheap and cannot fail on your side. When it
takes time or can fail, reserve the credit first with a hold.

## Add a credit hold

A hold reserves credit for work in progress, so the same credit cannot be spent twice.
The app keeps holds in its own table and reports their total through `Config.Holds`:

```go
credits.Config{
	// ...
	Holds: func(ctx context.Context, tx *sql.Tx, accountID string) (int64, error) {
		var held int64
		err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(sum(reserved_cents), 0)
			FROM jobs
			WHERE account_id = $1 AND status = 'pending'`, accountID,
		).Scan(&held)
		return held, err
	},
}
```

Reserve and capture inside `WithAccount`, which locks the account. The app's changes and
the charge commit together, or not at all:

```go
// Reserve.
err := cr.WithAccount(ctx, accountID, func(tx *credits.Tx) error {
	available, err := tx.Available()
	if err != nil {
		return err
	}
	if cost > available {
		return credits.ErrInsufficient
	}
	_, err = tx.SQL().ExecContext(ctx, `
		INSERT INTO jobs (id, account_id, reserved_cents)
		VALUES ($1, $2, $3)`, jobID, accountID, cost)
	return err
})

// Capture: settle the hold and charge what the job cost, in one transaction.
err = cr.WithAccount(ctx, accountID, func(tx *credits.Tx) error {
	if _, err := tx.SQL().ExecContext(ctx, `
		UPDATE jobs
		SET status = 'done'
		WHERE id = $1 AND status = 'pending'`, jobID); err != nil {
		return err
	}
	return tx.Capture(actualCost, "job:"+jobID, "Job")
})
```

`Capture` does not check the available credit, because the hold did when the work
started: finished work is charged even if a refund lowered the balance since. Charge no
more than the hold reserved.

Rules for holds:
- Lock nothing of the app's before `WithAccount`, and do no remote calls inside it.
- Release holds of failed or abandoned work, for example with a job that `a.Every` runs.
  Holds also defer credit expiry.

## Change the design

**Restyle.** Override the design tokens in `static/app.css`:

```css
:root {
    --accent: #0f766e;
    --radius: 4px;
    --font-sans: "Inter", system-ui, sans-serif;
}
```

Change the name, navigation, footer and head content through `ui.Design` in
`layout.go`.

**Replace.** Write your own layout and pass it wherever a `ui.Layout` goes. Include
`ui.Head` in `<head>` and `ui.LiveRegion` at the end of `<body>`, so HTMX and dialogs
work. Link `ui/base.css` to keep the default pages styled, or style the component
classes it defines yourself.

```go
layout := ui.Layout{
	Assets: assets,
	Page: func(c *gin.Context, title string, body templ.Component) templ.Component {
		return myLayout(c, assets, title, body)
	},
}
```

`examples/textlab/layout.templ` is a complete custom layout.

## Give the emails your look

The emails C4Stack writes, `identity/local`'s codes and notices, `credits/alerts`'
alert and `credits/expiry`'s warning, are plain text. Give their module a `Layout` and each gets an HTML version
too, in the app's look, beside the same text: mail apps show the HTML, and people who
prefer text, or whose mail app shows none, read the text. The words stay the defaults,
in the app's name.

A layout is a Templ component with an `email.Page` parameter. It writes the whole
document, with the page's `Body` in it:

```templ
templ emailLayout(p email.Page) {
	<!DOCTYPE html>
	<html lang="en">
		<head>
			<meta charset="utf-8"/>
			<meta name="viewport" content="width=device-width, initial-scale=1"/>
			<title>{ p.Subject }</title>
			<style>
				body { margin: 0; padding: 24px 12px; background: #f7f7f5; color: #1f2328; font: 16px/1.6 system-ui, sans-serif; }
				.code { font: 600 26px/1.3 ui-monospace, monospace; letter-spacing: 0.1em; }
				.button { display: inline-block; padding: 10px 18px; background: #0f766e; color: #fff; border-radius: 6px; text-decoration: none; }
			</style>
		</head>
		<body>
			<div style="display: none; max-height: 0; overflow: hidden">{ p.Preview }</div>
			<p><strong>Acme</strong></p>
			@p.Body
		</body>
	</html>
}
```

```go
idp, err := local.New(a, local.Config{
	// ...
	Layout: emailLayout,
})
_, err = expiry.New(a, cr, expiry.Config{
	// ...
	Layout: emailLayout,
})
```

The body is a `p` for each paragraph, a `p.code` for a code to copy and a `p.action`
holding an `a.button` for a link. Mail apps load nothing from the web unasked, and many
keep only a `style` element in the head, so put the styles there, and link no
stylesheet, font or picture. `Preview` is the message's text on one line: mail apps show
the start of each email in their lists, so a layout that puts its own words first, such
as the app's name, puts `Preview` before them, hidden.

`Layout` styles the default words only. An app that writes its own with `Message`
writes the HTML too, by hand or with an `email.Body` and `email.Compose`, so a module
refuses the two together. `examples/textlab/email.templ` is a complete layout.

## Send news

News, and any mail people can unsubscribe from, isn't transactional: Scaleway's
Transactional Email forbids it, and its adapter refuses a message with an unsubscribe
address. Send it through a provider for such mail, such as Lettermint's broadcast
routes, with a sender of its own beside the transactional one:

```go
news, err := lettermint.New(lettermint.Config{
	Token:    cfg.LettermintToken, // from the secret store
	Route:    "news",              // the broadcast route's slug, not its ID
	From:     "news@acme.example",
	FromName: "Acme",
})

_, err = news.Send(ctx, email.Message{
	To:          address,
	Subject:     subject,
	Text:        text,
	HTML:        html, // <img src="cid:chart@acme.example">
	Unsubscribe: unsubscribeURL(account),
	Inline:      []email.Inline{{ContentID: "chart@acme.example", Name: "chart.png", ContentType: "image/png", Data: png}},
	Key:         fmt.Sprintf("news-%d-%s", issue, account), // a retry doesn't send it twice
})
```

`Unsubscribe` gives mail apps their own unsubscribe button, which large providers
require of bulk mail. The address must unsubscribe the person on a POST of
`List-Unsubscribe=One-Click`, with no sign-in, CSRF token or question: mount it outside
`web.CSRF` and authorise it with a token in the address that only the app can make,
such as an HMAC of the account's ID. A visit to it, from the link in the message, shows
a page that asks first, since mail scanners follow links. Images go in the message,
not linked from the web, so opening it tells nobody anything. In development, `email/smtp`
to Mailpit takes the same messages.

## Move or replace an account page

**Move.** The keys and credits pages go wherever their group is. The account pages go
where `accounts.Config.Paths` says; every redirect and link follows:

```go
accts, err := accounts.New(a, idp, accounts.Config{Paths: accounts.Paths{
	Settings: "/preferences",
	Delete:   "/preferences/close",
}})
```

**Replace.** Write the page you want on the module's functions instead of mounting the
module's page. The keys page uses `keys.List`, `keys.Create`, `keys.Rename`,
`keys.Revoke` and `keys.Delete`; the credits page uses `cr.Summary`, `cr.History`,
`cr.Quote`, `cr.Purchase` and `cr.PaymentStatus`.

To replace one account page, mount the others from `accts.Pages` at their paths, and
yours at its path:

```go
p := accts.Pages(layout)
r.GET("/account/settings", accts.RequireSignIn, mySettings) // yours
r.GET("/account/delete", accts.RequireSignIn, p.DeleteForm)
r.POST("/account/delete", accts.RequireSignIn, p.Delete)
r.POST("/logout", web.CSRF, p.Logout)
r.GET("/auth/email-unverified", p.Unverified)
r.GET("/account/deleted", p.Deleted)
r.GET("/account/email-changed", p.EmailChanged)
```

Keeping the default settings page, mount `p.Settings` on a group at its path and call
`p.MountProfile` on that group, so the provider's profile UI works.

## Allow more in the Content Security Policy

The default policy allows only the app's own origin. Add sources for every route:

```go
web.New(web.Config{
	// ...
	CSP: web.CSP{Images: []string{"https://images.acme.example"}, Connect: []string{"https://api.acme.example"}},
})
```

Or for one group only:

```go
r.Group("/maps", web.AllowCSP(web.CSP{Frames: []string{"https://maps.example"}}))
```

## Use C4Stack's own sign-in

`identity/local` signs people in with a code sent by email, or a passkey, and keeps its
users in the app's database. It needs the app's secret key and an email sender:
Scaleway's adapter in production, or `email/smtp` to a local Mailpit in development.

```go
// main.go: its migrations go after accounts'.
Migrations: []app.Migrations{accounts.Migrations, local.Migrations, {Namespace: "app", Files: migrations.Files}},

// setup
idp, err := local.New(a, local.Config{
	AppName:      "Acme",
	PublicURL:    cfg.PublicURL,
	SecretKey:    cfg.SecretKey,
	Sender:       mailer, // scaleway.New(...) or smtp.New(smtp.Config{URL: "smtp://localhost:1025", From: ...})
	SignedInPath: "/account",
})
if err != nil {
	return err
}
accts, err := accounts.New(a, idp, accounts.Config{}) // lends idp its hooks

// routes.go
idp.Mount(r, layout)   // /login and its steps
accts.Mount(r, layout) // the settings page embeds the profile UI
```

Give `local.Config.Origins` the same list as `web.Config.Origins`. Passkeys belong to
`RPID`, the public URL's host by default; it must never change once people have
passkeys. An app on `app.acme.example` whose passkeys should work across `acme.example`
sets it to `acme.example`.

The emails are plain text, in the app's name, and never name C4Stack. `Config.Layout`
gives them an HTML version in the app's look too ([Give the emails your
look](#give-the-emails-your-look)). To use your own words, set `Config.Message`. It
writes every kind of email, from a `Notice` that carries what the email says (the code,
the addresses, the passkey's name, the device, the time and a reference for support):

```go
Message: func(n local.Notice) email.Message {
	return email.Message{Subject: subject(n), Text: text(n)} // a case for each local.Kind
},
```

To keep an app to some people, such as staff, set `Config.Allow`: only the addresses it
allows sign up and sign in, and someone taken off the list is signed out at their next
request.

```go
Allow: func(address string) bool { return slices.Contains(cfg.Staff, address) },
```

`Config.Note` adds the app's own words under the sign-in form, where people sign up
too, such as the news it will email them:

```go
Note: templ.Raw(`<p>We email you news now and then. Turn it off on your account page.</p>`),
```

The security values (code length and lifetime, attempts, session lifetimes, limits) are
fixed. The one setting is `MaxCodesPerHour`, an optional ceiling on the codes the whole
app sends in an hour, to protect the sending domain. `docs/sign-in.md` explains every
flow and limit, and `docs/operations.md` the runbooks.

## Sign other services in with OpenID Connect

`oidc` makes the app an OpenID Connect provider: another service, such as an app of
yours on another domain, signs people in with the app's accounts. Every client is a
server with a secret, using the authorization code flow with PKCE.

```go
// main.go: after accounts'.
Migrations: []app.Migrations{accounts.Migrations, local.Migrations, oidc.Migrations, {Namespace: "app", Files: migrations.Files}},

// setup
provider, err := oidc.New(a, accts, oidc.Config{
	Issuer:         cfg.PublicURL,  // never changes once clients sign people in
	SecretKey:      cfg.SecretKey,
	Client:         clients.Get,    // your lookup: an oidc.Client, or oidc.ErrUnknownClient
	Allow:          mayUse,         // optional: an error refuses that account for that client
	Reauthenticate: idp.ConfirmURL, // optional: for clients that ask for a fresh sign-in
})

// routes.go: at the root, where discovery lives.
provider.Mount(r, layout)
```

Keep clients in configuration or in a table of your own. Make each secret with
`oidc.NewSecret()`, give the secret to the client once, and store only the hash; a
secret that arrives from a secret store goes through `oidc.HashSecret` when the app
starts. Register each redirect URI exactly as the client sends it. The client is then
configured with:

- the issuer, the app's public URL, from which it discovers the endpoints at
  `/.well-known/openid-configuration`;
- its client ID and secret, sent as `client_secret_basic` or `client_secret_post`;
- the scopes `openid email`, and `profile` for the account's name when the app asks
  for names (see "Ask for names").

It keys its users by the issuer and the `sub` claim, the account's ID, never by email:
the address can change, and the subject never does. `docs/architecture.md` lists what
the provider checks and what it doesn't offer.

## Serve an internal API

An API that only other services call, such as a staff app of yours asking this one for
accounts or subscription reviews, goes on a second server, at an address the ingress
doesn't route, with an engine of its own: `web.NewInternal`. Every request needs a
bearer token whose SHA-256 the app keeps.

```go
// config.go: the address, and the hash of the caller's token, from a secret store.
InternalAddr      string   // ACME_INTERNAL_ADDR, such as ":8081"
InternalTokenHash []string // ACME_INTERNAL_TOKEN_SHA256, comma-separated for a rotation

// setup
internal, err := web.NewInternal(web.InternalConfig{TokenHashes: cfg.InternalTokenHash})
if err != nil {
	return err
}
v1 := internal.Group("/v1")
v1.GET("/reviews", func(c *gin.Context) {
	reviews, err := subs.Reviews(c.Request.Context())
	if err != nil {
		web.Log(c).Error("reviews", "error", err)
		c.Status(http.StatusInternalServerError)
		return
	}
	c.JSON(http.StatusOK, gin.H{"reviews": reviews})
})
a.Serve(web.Server{Addr: cfg.Addr, Handler: handler, HealthPath: "/health"})
if cfg.InternalAddr != "" {
	a.Serve(web.Server{Addr: cfg.InternalAddr, Handler: internal})
}
```

Make the caller's token and its hash once, give the token to the caller and the hash to
the app, each through its secret store:

```sh
token=$(openssl rand -hex 32)
printf %s "$token" | sha256sum | cut -d' ' -f1   # the hash
```

To replace a token, list the new hash beside the old one, move the caller to the new
token, then drop the old hash. The internal server has no health endpoints of its own:
probes use the public one's. In Kubernetes, give the internal port a Service of its own
that no Ingress names, and a NetworkPolicy that lets only the caller's pods reach it.
`docs/architecture.md` ("web", "app") has what the engine checks and how the servers
start and stop.

## Ask for names

Accounts have no name unless the app asks for one, as an app where people see each
other does:

```go
accts, err := accounts.New(a, idp, accounts.Config{Names: true})
```

A new account then gives its name on `/account/name` (`Paths.Name`) before its first
signed-in page, and changes it on the settings page; deleting an account never needs
one. Read it as `accounts.Current(c).Name`. The `oidc` provider gives it to clients that
ask for the `profile` scope.

## Replace a provider

Providers are small interfaces. Implement one and pass it where the default goes:

| Interface | Methods | Passed to |
|---|---|---|
| `identity.Provider` | `Name`, `Authenticate`, `Logout`, `Delete` | `accounts.New` |
| `payments.Provider` | `Name`, `CheckoutOrigin`, `CreateCheckout`, `ParseWebhook` | `credits.Config.Payments` |
| `email.Sender` | `Send` | `alerts.Config.Sender`, `local.Config.Sender` |
| `email.TrackingSender` | `Send`, `Delivery` | `expiry.Config.Sender` |

```go
type Keycloak struct{ /* ... */ }

func (k *Keycloak) Name() string { return "keycloak" }
func (k *Keycloak) Authenticate(r *http.Request) (identity.Identity, error) { /* validate the session */ }
func (k *Keycloak) Logout(w http.ResponseWriter, r *http.Request) error     { /* end it */ }
func (k *Keycloak) Delete(ctx context.Context, r *http.Request) error       { /* delete the user, confirmed */ }

accts, err := accounts.New(a, keycloak, accounts.Config{})
```

The contracts that matter:
- `Authenticate` returns `identity.ErrNoSession` when there is no valid session, and
  reports only verified email addresses as verified. A new identity joins the account
  that has its verified address, so this is what keeps accounts safe.
- `Delete` returns nil only after the provider confirmed the deletion.
- `ParseWebhook` verifies the signature before anything else. A refund or dispute
  gives `PaidCents`, what the payment it reverses came to, in its own currency: without
  it, credits sends the reversal to review.

A provider that keeps its users in the app's database implements
`identity.TxProvider` too. `accounts.New` then lends it the hooks that create accounts
and change addresses inside the provider's own transactions, and deletes its users in
the transaction that deletes the account.

Accounts find their identities by provider name and subject. When an app switches
identity provider, each user's first sign-in with the new provider joins the account
that has their verified address, so users keep their accounts.

Test substitutes live in `_test.go` files. `examples/textlab/testing_test.go` has a test
identity provider and a test payment provider.

## Run a process without sign-in or payments

An API gateway that authenticates with API keys and charges credit needs neither the
identity provider nor the payment provider, and should not hold their secrets. Pass a
nil identity provider and no payments:

```go
accts, err := accounts.New(a, nil, accounts.Config{})
keys, err := apikeys.New(a, apikeys.Config{Prefix: "acme"})
cr, err := credits.New(a, accts, credits.Config{Holds: heldByRequests})

api := r.Group("/v1", keys.RequireKey)
```

`RequireSignIn`, the account pages and `Delete` are then unavailable. Inside the
transaction that reserves credit for a request, `keys.LockActive` checks that the key is
still active, so a key revoked meanwhile cannot spend:

```go
err := cr.WithAccount(ctx, key.AccountID, func(tx *credits.Tx) error {
	if err := keys.LockActive(ctx, tx.SQL(), key.AccountID, key.ID); err != nil {
		return err
	}
	// reserve, as in "Add a credit hold"
})
```

## Adopt an existing database

An app that created its tables before it used C4Stack can keep them. Module migrations
use `IF NOT EXISTS` throughout, so they adopt tables that already have the module's
shape and add what is missing, such as new columns and tables.

1. Match the module tables. `docs/architecture.md` lists each module's tables; the
   module's `migrations/001_initial.sql` is the exact shape. Columns the app added of
   its own can stay.
2. List the app's existing migration files first, in their own namespace, then the
   modules, then a new namespace for the app's later migrations:

   ```go
   Migrations: []app.Migrations{
   	{Namespace: "acme", Files: legacy.Files}, // the files that created the tables
   	accounts.Migrations,
   	apikeys.Migrations,
   	credits.Migrations,
   	{Namespace: "acme_app", Files: migrations.Files},
   },
   ```

3. Run `migrate`. A history recorded without namespaces is converted: each recorded
   file goes to the set that has a file with the same version and checksum. A recorded
   file that no set has stops the run before anything changes.

Keep each step additive, so the release before the move keeps running against the
converged database while a deployment switches over.

Expiry warnings the app sent before the move count only if it knows they were
delivered. Otherwise leave them out: their recipients are warned again, and their
credit expires a full notice period after that warning arrives. `internal/porttest` moves
Searchbase Cloud's database this way and checks every step.

## Add an operator command

Register it in `setup`. It runs as `acme <name> [arguments]`, or `task run -- <name>`
during development:

```go
a.Command(app.Command{
	Name:  "notes purge",
	Usage: "<days>",
	Help:  "Delete notes older than the given number of days.",
	Run: func(ctx context.Context, args []string) error {
		// ...
		return nil
	},
})
```

For work on a schedule while the app serves, use `a.Every`. Take a database lock if
replicas must not run it twice at once.

## Test the app

Integration tests use a fresh database on a disposable PostgreSQL server that
`task test:integration` starts. Mark them with the `integration` build tag:

```go
//go:build integration

func TestNotes(t *testing.T) {
	a := apptest.New(t, app.Config{Name: "acme", Migrations: []app.Migrations{
		accounts.Migrations,
		{Namespace: "app", Files: migrations.Files},
	}})
	accts, err := accounts.New(a, testIdentity{}, accounts.Config{})
	// ...
}
```

`apptest.New` applies the migrations and gives the test an `App`. Wire what the test
needs with test providers.

## Upgrade the framework

```sh
task framework:update VERSION=v0.3.0   # or VERSION=0.3.0
```

It moves the Go dependency and the shared tasks to the release together, then tidies,
regenerates, tests and builds. Then:
1. Read the [release notes](https://github.com/coolapso/c4stack/releases).
2. Run `task db:migrate` locally.
3. Deploy: run the migrate job before rolling out the new image.

`task check` fails if the `FRAMEWORK_VERSION` in `Taskfile.yml` and the release in
`go.mod` ever differ.

## Change a shared task

List the task under `excludes` in the include, and define your own with the same name:

```yaml
includes:
  shared:
    taskfile: https://github.com/coolapso/c4stack.git//taskfiles/app.yml?ref={{.FRAMEWORK_VERSION}}
    flatten: true
    excludes: [build]

tasks:
  build:
    cmds:
      - CGO_ENABLED=0 go build -tags netgo -o bin/acme .
```

Add new tasks under `tasks` the same way.
