// Package alerts emails account owners when their credit drops below an amount they
// chose. An account has no alert until the app calls Set for it, from a form of its own.
//
// Each drop sends one email. After it, the account is not alerted again until added
// credit has brought the balance back to the amount. The ledger decides that, so a
// purchase spent between two runs still counts.
//
// Alerts go only to an account's primary address while one of its identities verifies
// it. They run every minute while the app serves. The balance is the ledger's: credit
// the app holds for work in progress still counts.
package alerts

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"time"

	"github.com/coolapso/c4stack/app"
	"github.com/coolapso/c4stack/credits"
	"github.com/coolapso/c4stack/email"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrations create the alerts table. List them after credits.Migrations.
var Migrations = app.Migrations{Namespace: "credits_alerts", Files: sub(migrationFiles, "migrations")}

func sub(fsys fs.FS, dir string) fs.FS {
	s, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return s
}

// ErrInvalidThreshold means an alert's amount is not above zero.
var ErrInvalidThreshold = errors.New("alerts: the amount must be above zero")

// Notice is what an alert tells its recipient.
type Notice struct {
	To             string
	AppName        string
	BalanceCents   int64
	ThresholdCents int64
	CreditsURL     string
}

// Config configures alerts.
type Config struct {
	// Sender sends the alerts. It is required. Their delivery is not tracked: nothing
	// depends on an alert arriving.
	Sender email.Sender
	// AppName names the app in the default alert, such as "Acme".
	AppName string
	// CreditsURL is the absolute URL of the credits page, linked from the alert.
	CreditsURL string
	// Message writes the alert. Zero uses the default words, which name AppName. The
	// alert always goes to Notice.To, whatever the message's To says.
	Message func(Notice) email.Message
	// Layout gives the default alert an HTML version in the app's look, beside its text.
	// Zero sends it as text alone. It styles only the default words: with Message, the
	// app writes the HTML too, so the two can't be set together.
	Layout email.Layout
	// OnRun, if set, receives the outcome of every run. Use it to record metrics. It
	// must return quickly.
	OnRun func(ctx context.Context, r Result, err error)
}

// Alerts is the low-credit alerts module.
type Alerts struct {
	app *app.App
	cfg Config
}

// New returns the alerts module. It sends due alerts every minute while the app serves.
func New(a *app.App, cfg Config) (*Alerts, error) {
	for _, m := range []app.Migrations{credits.Migrations, Migrations} {
		if err := a.Require(m); err != nil {
			return nil, err
		}
	}
	switch {
	case cfg.Sender == nil:
		return nil, errors.New("alerts: an email sender is required")
	case cfg.AppName == "":
		return nil, errors.New("alerts: AppName is required")
	case cfg.Message != nil && cfg.Layout != nil:
		return nil, errors.New("alerts: set Message or Layout, not both; Layout styles the default alert, and Message replaces it")
	}
	if u, err := url.Parse(cfg.CreditsURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("alerts: CreditsURL must be an absolute URL")
	}
	al := &Alerts{app: a, cfg: cfg}
	a.Every("low-credit alerts", time.Minute, func(ctx context.Context) error {
		_, err := al.Run(ctx)
		return err
	})
	return al, nil
}

// Threshold returns the amount the account is alerted below, or 0 without an alert.
func (al *Alerts) Threshold(ctx context.Context, accountID string) (int64, error) {
	var cents int64
	err := al.app.DB().QueryRowContext(ctx, `
		SELECT threshold_cents
		FROM credit_alerts
		WHERE account_id = $1`, accountID,
	).Scan(&cents)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return cents, err
}

// Set alerts the account's owner when the balance drops below cents. It reports whether
// the balance is already below: the owner chose the amount knowing it, so the first
// alert then waits for the next drop. The app should say so.
func (al *Alerts) Set(ctx context.Context, accountID string, cents int64) (alreadyBelow bool, err error) {
	if cents <= 0 {
		return false, ErrInvalidThreshold
	}
	err = al.app.DB().QueryRowContext(ctx, `
		INSERT INTO credit_alerts (account_id, threshold_cents, alerted_at)
		SELECT $1::uuid, $2::bigint,
		       CASE WHEN COALESCE(sum(amount_cents), 0) < $2::bigint THEN statement_timestamp() END
		FROM credit_ledger
		WHERE account_id = $1::uuid
		ON CONFLICT (account_id) DO UPDATE
		SET threshold_cents = excluded.threshold_cents,
		    alerted_at = excluded.alerted_at,
		    retry_after = NULL
		RETURNING alerted_at IS NOT NULL`, accountID, cents,
	).Scan(&alreadyBelow)
	return alreadyBelow, err
}

// TurnOff removes the account's alert. Removing one that isn't there succeeds.
func (al *Alerts) TurnOff(ctx context.Context, accountID string) error {
	_, err := al.app.DB().ExecContext(ctx, `
		DELETE FROM credit_alerts
		WHERE account_id = $1`, accountID,
	)
	return err
}

// Result counts what one run did.
type Result struct {
	// Sent counts alerts the email provider accepted, and Failed the accounts whose
	// alert could not be sent or recorded. A later run tries those again.
	Sent   int
	Failed int
}

const (
	batchSize = 100
	// retryAfter is how long an account waits after its email could not be sent, so a
	// refused address or an outage is not tried every minute.
	retryAfter = 15 * time.Minute
)

// due selects from the accounts to alert: below their amount, and either not alerted
// yet or brought back to the amount by credit added since.
const due = `
	FROM credit_alerts c
	JOIN accounts a ON a.id = c.account_id
	CROSS JOIN LATERAL (
	    SELECT COALESCE(sum(l.amount_cents), 0)::bigint AS cents
	    FROM credit_ledger l
	    WHERE l.account_id = c.account_id
	) balance
	WHERE balance.cents < c.threshold_cents
	    AND (c.retry_after IS NULL OR c.retry_after <= statement_timestamp())
	    AND a.deletion_started_at IS NULL
	    AND EXISTS (
	        SELECT 1
	        FROM account_identities v
	        WHERE v.account_id = a.id AND v.email = a.primary_email AND v.email_verified
	    )
	    AND (c.alerted_at IS NULL OR EXISTS (
	        SELECT 1
	        FROM credit_ledger added
	        WHERE added.account_id = c.account_id
	            AND added.amount_cents > 0
	            AND added.created_at > c.alerted_at
	            AND (
	                SELECT sum(l.amount_cents)
	                FROM credit_ledger l
	                WHERE l.account_id = c.account_id AND l.created_at <= added.created_at
	            ) >= c.threshold_cents
	    ))`

// Run sends every due alert, once, and reports the outcome to Config.OnRun. Replicas may
// run it at the same time.
func (al *Alerts) Run(ctx context.Context) (Result, error) {
	r, err := al.run(ctx)
	if al.cfg.OnRun != nil {
		al.cfg.OnRun(ctx, r, err)
	}
	return r, err
}

func (al *Alerts) run(ctx context.Context) (Result, error) {
	var r Result
	after := ""
	for {
		batch, err := al.dueAccounts(ctx, after)
		if err != nil {
			return r, err
		}
		for _, id := range batch {
			sent, err := al.alert(ctx, id)
			if sent {
				r.Sent++
			}
			if err != nil {
				r.Failed++
				al.app.Log().Warn("a low-credit alert failed", "account_id", id, "sent", sent, "error", err)
			}
		}
		if len(batch) < batchSize {
			return r, nil
		}
		after = batch[len(batch)-1]
	}
}

// dueAccounts returns the next batch of accounts to alert, after the account ID after.
func (al *Alerts) dueAccounts(ctx context.Context, after string) ([]string, error) {
	rows, err := al.app.DB().QueryContext(ctx, `
		SELECT c.account_id::text`+due+`
		    AND c.account_id::text > $1
		ORDER BY c.account_id::text
		LIMIT $2`, after, batchSize,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		batch = append(batch, id)
	}
	return batch, rows.Err()
}

// alert sends one account's alert if it is still due, and reports whether the provider
// accepted it. The alert is recorded before it is sent and committed after, under the
// row's lock: a database that can't record it never sends it over and over, and another
// replica skips the account meanwhile. If only the commit fails, it is sent again.
func (al *Alerts) alert(ctx context.Context, accountID string) (bool, error) {
	tx, err := al.app.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	n := Notice{AppName: al.cfg.AppName, CreditsURL: al.cfg.CreditsURL}
	var readAt time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT a.primary_email, balance.cents, c.threshold_cents, statement_timestamp()`+due+`
		    AND c.account_id = $1
		FOR UPDATE OF c SKIP LOCKED`, accountID,
	).Scan(&n.To, &n.BalanceCents, &n.ThresholdCents, &readAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // topped up, turned off or alerted meanwhile
	}
	if err != nil {
		return false, err
	}
	// Credit added after the balance was read counts towards the next alert.
	if _, err := tx.ExecContext(ctx, `
		UPDATE credit_alerts
		SET alerted_at = $2, retry_after = NULL
		WHERE account_id = $1`, accountID, readAt,
	); err != nil {
		return false, err
	}

	m, err := al.message(ctx, n)
	if err == nil {
		_, err = al.cfg.Sender.Send(ctx, m)
	}
	if err != nil {
		_ = tx.Rollback()
		_, retryErr := al.app.DB().ExecContext(ctx, `
			UPDATE credit_alerts
			SET retry_after = statement_timestamp() + make_interval(secs => $2)
			WHERE account_id = $1`, accountID, retryAfter.Seconds(),
		)
		return false, errors.Join(err, retryErr)
	}
	return true, tx.Commit()
}

// message writes the alert: the app's Message, or the default words in the app's
// Layout. It always goes to n.To.
func (al *Alerts) message(ctx context.Context, n Notice) (email.Message, error) {
	var m email.Message
	if al.cfg.Message != nil {
		m = al.cfg.Message(n)
	} else {
		var err error
		if m, err = defaultMessage(ctx, n, al.cfg.Layout); err != nil {
			return email.Message{}, err
		}
	}
	m.To = n.To
	return m, nil
}

// defaultMessage writes the alert in the default words.
func defaultMessage(ctx context.Context, n Notice, layout email.Layout) (email.Message, error) {
	threshold := credits.FormatEuros(n.ThresholdCents)
	var b email.Body
	b.Paragraph("Hello,")
	b.Paragraph(fmt.Sprintf("Your %s balance is %s, below the %s you asked to be alerted at.", n.AppName, credits.FormatEuros(n.BalanceCents), threshold))
	b.Link("Add credit", n.CreditsURL)
	b.Paragraph("You get this email once each time your balance drops below that amount.")
	return email.Compose(ctx, fmt.Sprintf("Your %s credit is below %s", n.AppName, threshold), b, layout)
}
