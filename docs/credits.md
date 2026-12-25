# Credits contract

The `credits` module keeps prepaid credit for accounts. This page lists what it
guarantees, what the app decides, and what each payment webhook does.

## Money

- One credit is one EUR cent. Amounts are integers.
- The server prices every purchase. The browser sends the amount of credit it wants,
  and the server checks it against `Policy` and computes the fee. The payment provider
  never decides what is credited.
- `Policy` holds the app's business values: the purchase limits and the fee. The
  framework has no defaults for them. One purchase charges at most €999,999.99, fee
  included.
- Without a payment provider, nothing can be bought, and everything else on this page
  still holds.

## Ledger rules

Every change to credit is a row in `credit_ledger`:

| Kind | Sign | Written by |
|---|---|---|
| `top_up` | + | the webhook, for a paid purchase; another module, for an order it took (`Tx.CreditOrder`) |
| `refund`, `chargeback` | − | the webhook, for a refunded or disputed purchase; another module (`Tx.ReverseOrder`) |
| `usage` | − | the app, for work (`Debit`, `Tx.Debit`, `Tx.Capture`) |
| `adjustment` | ± | the app or an operator (`Adjust`, `Deduct`, `credits adjust`) |
| `expiry` | − | credit expiry, when that module is enabled |
| `forfeit` | − | account deletion, for remaining credit |
| `transfer` | ± | another module, moving an account's credit to another account (`Transfer`) |

Entries for payments carry the purchase and the provider's event ID; the app's entries
carry its reference; any entry can carry a description, which `credits.Label` shows
people.

These rules hold:
- **Every mutation locks the account row.** Concurrent debits cannot overdraw.
- **A payment is credited at most once, and reversed at most once.** Unique indexes on
  the purchase and the event ID enforce it, however often the provider retries.
- **The app's charges and adjustments are idempotent per account and reference.**
  Repeating one with the same reference and amount succeeds without a second entry. The
  same reference with another amount returns `ErrConflict`.
- **Debits never take available credit below zero.** Available credit is the balance
  minus what the app's `Holds` function reports. `Capture`, adjustments and reversals
  can make the balance negative. `Deduct` is the adjustment that can't: it takes credit
  away only within the available credit, and returns `ErrInsufficient` beyond it.
- **A transfer moves the whole balance once.** `Transfer` locks both accounts, refuses
  while the app holds any of the first account's credit (`ErrHeld`), and writes one
  entry on each account with the same reference. It moves the first account's purchases
  too, so a later refund takes the credit back from the account that now has it.
- **The ledger is append-only.** A trigger rejects changes and deletes. Corrections are
  new entries.
- **The one exception is account deletion.** The remaining positive balance is
  forfeited first, then the account's entries and purchases lose their link to the
  account and the entries lose their descriptions. The amounts stay, for accounting.

## Holds

An app that reserves credit for work in progress keeps the reservations in its own
table and reports them through `Config.Holds`. To reserve:

```go
err := cr.WithAccount(ctx, accountID, func(tx *credits.Tx) error {
	avail, err := tx.Available()
	if err != nil {
		return err
	}
	if cost > avail {
		return credits.ErrInsufficient
	}
	_, err = tx.SQL().ExecContext(ctx, `INSERT INTO jobs (id, account_id, reserved_cents) VALUES ($1, $2, $3)`, jobID, accountID, cost)
	return err
})
```

When the work is done, settle the reservation and charge it in one `WithAccount`:
update the app's row, then call `tx.Capture` with a reference unique to the work.
`Capture` charges even if the balance fell below the reserved amount meanwhile, because
the hold already approved the work. Release reservations of failed or abandoned work.

`WithAccount` locks the account first, so lock nothing of the app's before it. The app's
changes and the module's charges commit together or not at all. Do no remote calls
inside it.

## Payment webhooks

The webhook credits what the stored purchase says, never what the event says. It
finds the purchase by the purchase ID sent to the checkout, then by the provider's
checkout ID, then by its order ID. Without a payment provider, it answers 404.

| Event | Situation | Response | Effect |
|---|---|---|---|
| Any | Signature or body invalid | 400 | Nothing |
| Any | Not about this app's payments | 200 | Nothing |
| Any | Database or other transient failure | 503 | Nothing; the provider retries |
| Paid | Unpaid purchase, amount and currency match | 200 | Purchase paid; credit granted once |
| Paid | Already paid, refunded or disputed | 200 | Nothing |
| Paid | Amount, currency or checkout differs, or a discount code lowered the price | 200 | Review |
| Paid | The account was deleted | 200 | Purchase paid, no credit; review for a refund |
| Refund or dispute | Paid purchase, all of the payment | 200 | Credit reversed once, even below zero |
| Refund or dispute | Already reversed | 200 | Nothing |
| Refund or dispute | Part of the payment, or the event doesn't say what was paid, or the checkout or order differs | 200 | Review |
| Refund or dispute | Purchase not yet paid | 200 | Review |
| Refund or dispute | The account was deleted | 200 | Purchase marked reversed; no ledger change |
| Any | No matching purchase | 200 | Review |
| Any | The adapter flagged it, such as a refund that has not succeeded | 200 | Review |

A purchase is priced in its own currency, such as EUR, but Creem can let the buyer pay
in theirs, such as SEK: a refund or dispute is then in that currency. So a payment is
checked against the price, in the price's currency, and a refund or dispute against what
its payment came to, in the same event and currency.

Creem retries a failed delivery after 30 seconds, 5 minutes, 30 minutes and 6 hours, then
gives up. A failure that lasts longer needs the operator: compare Creem's dashboard with
`credits reviews` and adjust.

Logs carry event, purchase and account IDs and the outcome. They never contain webhook
bodies, buyer names or email addresses.

## Orders another module took

A module that sells credit outside the credits checkout, such as `credits/marketplace` on
a provider's marketplace, records each paid order with `Tx.CreditOrder`, inside a
transaction where it holds the account's lock (`Lock`). The order becomes a purchase like
any other: paid, with its credit, fee and price, credited once per provider order, and
kept without the account if the account is deleted. The module, not the provider's event,
says what the order buys. `Tx.ReverseOrder` takes the credit back once; if the payment
webhook reversed the purchase first, it changes nothing, and the other way round. An
order that doesn't fit is recorded with `Review` for an operator.

## Reviews

A review is an event that was not applied, with a fixed reason. Operators handle them
with the app's commands:

```sh
acme credits reviews                          # list open reviews
acme credits adjust <account-id> <cents> <reference> <description…>
acme credits resolve <review-id> <what you did>
```

Common cases:
- **`partial_reversal`**: decide how much credit to remove, and `credits adjust` it.
- **`reversal_before_payment`**: wait for the paid event; once the credit was granted,
  remove it with `credits adjust`.
- **`paid_after_account_deleted`**: refund the payment in the provider's dashboard.
- **A dispute won** (the bank returned the money): restore the credit with
  `credits adjust` and a unique reference.
