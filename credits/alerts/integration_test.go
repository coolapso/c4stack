//go:build integration

package alerts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/coolapso/c4stack/accounts"
	"github.com/coolapso/c4stack/app"
	"github.com/coolapso/c4stack/app/apptest"
	"github.com/coolapso/c4stack/credits"
	"github.com/coolapso/c4stack/email"
)

type outbox struct {
	mu     sync.Mutex
	sent   []email.Message
	refuse bool
}

func (o *outbox) Send(_ context.Context, m email.Message) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.refuse {
		return "", errors.New("mail server down")
	}
	o.sent = append(o.sent, m)
	return "id", nil
}

type fixture struct {
	t       *testing.T
	db      *sql.DB
	alerts  *Alerts
	mail    *outbox
	account string
	entries int
	last    Result
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	a := apptest.New(t, app.Config{Name: "test", Migrations: []app.Migrations{accounts.Migrations, credits.Migrations, Migrations}})
	f := &fixture{t: t, db: a.DB(), mail: &outbox{}}
	var err error
	f.alerts, err = New(a, Config{
		Sender:     f.mail,
		AppName:    "Acme",
		CreditsURL: "https://acme.example/account/credits",
		OnRun:      func(_ context.Context, r Result, _ error) { f.last = r },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(`INSERT INTO accounts (primary_email) VALUES ('ada@example.com') RETURNING id`).Scan(&f.account); err != nil {
		t.Fatal(err)
	}
	f.exec(`
		INSERT INTO account_identities (account_id, provider, subject, email, email_verified)
		VALUES ($1, 'test', 'ada', 'ada@example.com', true)`, f.account)
	return f
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

// credit changes the balance by cents.
func (f *fixture) credit(cents int64) {
	f.t.Helper()
	f.entries++
	f.exec(`
		INSERT INTO credit_ledger (account_id, amount_cents, kind, reference)
		VALUES ($1, $2, 'adjustment', $3)`, f.account, cents, fmt.Sprintf("test-%d", f.entries))
}

func (f *fixture) set(cents int64, wantBelow bool) {
	f.t.Helper()
	below, err := f.alerts.Set(context.Background(), f.account, cents)
	if err != nil || below != wantBelow {
		f.t.Fatalf("set %d: below=%t %v", cents, below, err)
	}
}

// run runs the alerts once and checks how many emails were sent since the start.
func (f *fixture) run(wantSent int) {
	f.t.Helper()
	if _, err := f.alerts.Run(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	if len(f.mail.sent) != wantSent {
		f.t.Fatalf("%d emails sent, want %d", len(f.mail.sent), wantSent)
	}
}

func TestAlertsOncePerDrop(t *testing.T) {
	f := newFixture(t)
	f.credit(1000)
	f.run(0) // off until the owner chooses an amount
	f.set(500, false)
	f.run(0)

	f.credit(-500)
	f.run(0) // at the amount is not below it
	f.credit(-3)
	f.run(1)
	m := f.mail.sent[0]
	if m.To != "ada@example.com" || m.Subject != "Your Acme credit is below €5.00" ||
		!strings.Contains(m.Text, "balance is €4.97, below the €5.00") || !strings.Contains(m.Text, "https://acme.example/account/credits\n") {
		t.Fatalf("message %+v", m)
	}

	f.credit(-3)
	f.run(1)
	f.credit(2) // still below: not a new drop
	f.run(1)

	f.credit(1000)
	f.run(1)
	f.credit(-1000)
	f.run(2)
}

func TestATopUpSpentBetweenRunsAlertsAgain(t *testing.T) {
	f := newFixture(t)
	f.credit(1000)
	f.set(500, false)
	f.credit(-600)
	f.run(1)
	f.credit(500)
	f.credit(-500)
	f.run(2)
	f.run(2)
}

func TestAnAmountAboveTheBalanceWaitsForTheNextDrop(t *testing.T) {
	f := newFixture(t)
	f.set(500, true) // an account without a ledger entry has no credit
	f.run(0)
	f.credit(600)
	f.run(0)
	f.credit(-200)
	f.run(1)
}

func TestTurningOffStopsAlerts(t *testing.T) {
	f := newFixture(t)
	f.credit(1000)
	f.set(500, false)
	if cents, err := f.alerts.Threshold(context.Background(), f.account); err != nil || cents != 500 {
		t.Fatalf("threshold %d %v", cents, err)
	}
	if err := f.alerts.TurnOff(context.Background(), f.account); err != nil {
		t.Fatal(err)
	}
	if cents, err := f.alerts.Threshold(context.Background(), f.account); err != nil || cents != 0 {
		t.Fatalf("threshold %d %v", cents, err)
	}
	f.credit(-900)
	f.run(0)
}

func TestAFailedEmailIsRetriedLater(t *testing.T) {
	f := newFixture(t)
	f.credit(1000)
	f.set(500, false)
	f.credit(-900)
	f.mail.refuse = true
	f.run(0)
	if f.last != (Result{Failed: 1}) {
		t.Fatalf("result %+v", f.last)
	}
	f.mail.refuse = false
	f.run(0) // held back
	f.exec(`UPDATE credit_alerts SET retry_after = now()`)
	f.run(1)
	f.run(1)
}

func TestOnlyVerifiedAddressesAreAlerted(t *testing.T) {
	f := newFixture(t)
	f.credit(1000)
	f.set(500, false)
	f.credit(-900)
	f.exec(`UPDATE account_identities SET email_verified = false`)
	f.run(0)
	f.exec(`UPDATE account_identities SET email_verified = true`)
	f.run(1)
}

func TestConcurrentRunsSendOneEmail(t *testing.T) {
	f := newFixture(t)
	f.credit(1000)
	f.set(500, false)
	f.credit(-900)
	f.alerts.cfg.OnRun = nil
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := f.alerts.Run(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	f.run(1)
}

func TestDeletingTheAccountDeletesItsAlert(t *testing.T) {
	f := newFixture(t)
	f.set(500, true)
	f.exec(`DELETE FROM accounts WHERE id = $1`, f.account)
	var left int
	if err := f.db.QueryRow(`SELECT count(*) FROM credit_alerts`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d alerts left %v", left, err)
	}
}

func TestAnAlertNeedsAnAmount(t *testing.T) {
	f := newFixture(t)
	for _, cents := range []int64{0, -1} {
		if _, err := f.alerts.Set(context.Background(), f.account, cents); !errors.Is(err, ErrInvalidThreshold) {
			t.Errorf("set %d: %v", cents, err)
		}
	}
}

func TestTheAppsMessageStillGoesToTheOwner(t *testing.T) {
	f := newFixture(t)
	f.alerts.cfg.Message = func(n Notice) email.Message {
		return email.Message{To: "someone@example.com", Subject: "Low", Text: credits.FormatEuros(n.BalanceCents)}
	}
	f.credit(1000)
	f.set(500, false)
	f.credit(-900)
	f.run(1)
	if m := f.mail.sent[0]; m.To != "ada@example.com" || m.Subject != "Low" || m.Text != "€1.00" {
		t.Fatalf("message %+v", m)
	}
}
