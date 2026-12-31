// Package budget counts what each team spends and remembers it for the period
// that its budget covers.
package budget

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Amount is money, in billionths of a dollar. A token can cost less than a
// millionth, and adding floats many times drifts.
type Amount int64

const dollar = 1_000_000_000

// Dollars converts a number of dollars to an Amount.
func Dollars(usd float64) Amount { return Amount(math.Round(usd * dollar)) }

// Dollars returns the amount in dollars.
func (a Amount) Dollars() float64 { return float64(a) / dollar }

func (a Amount) String() string { return fmt.Sprintf("%.2f USD", a.Dollars()) }

// Period is how long a budget lasts before it starts again from zero, by the
// calendar and in UTC.
type Period string

// The periods that a budget can have.
const (
	Day   Period = "day"
	Month Period = "month"
)

// Valid reports whether the period is one that exists.
func (p Period) Valid() bool { return p == Day || p == Month }

// name identifies the period that a moment belongs to.
func (p Period) name(t time.Time) string {
	if p == Day {
		return t.UTC().Format("2006-01-02")
	}
	return t.UTC().Format("2006-01")
}

// Ends returns when the period of a moment is over.
func (p Period) Ends(t time.Time) time.Time {
	year, month, day := t.UTC().Date()
	if p == Day {
		return time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
	}
	return time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC)
}

// Ledger holds what each team has spent.
//
// With Redis, every instance of the gateway shares one count. Each of them also
// remembers it, for the two ways in which Redis can fail: while it is down, an
// instance goes on counting from the last total it saw, and when it comes back
// empty, the instances give it back what they knew.
type Ledger struct {
	client redis.UniversalClient // nil keeps the count in this process
	now    func() time.Time

	mu       sync.Mutex
	accounts map[string]*account
}

type account struct {
	period string
	shared Amount // the highest total that Redis has given
	owed   Amount // what was spent here and Redis does not have yet
}

// NewMemory returns a ledger for a single instance.
func NewMemory() *Ledger {
	return &Ledger{now: time.Now, accounts: make(map[string]*account)}
}

// NewRedis returns a ledger that every instance with the same Redis shares.
func NewRedis(ctx context.Context, url string) (*Ledger, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parsing redis url: %w", err)
	}
	l := NewMemory()
	l.client = redis.NewClient(opts)
	if err := l.client.Ping(ctx).Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("connecting to redis: %w", err), l.Close())
	}
	return l, nil
}

// addScript adds to a total and returns it. A total lower than one that this
// instance has already seen means that Redis lost its data, so it goes up to
// that one first. Instances that do this at the same time agree on the result.
//
// KEYS[1] is the total, ARGV[1] the one seen, ARGV[2] the amount, and ARGV[3] the
// milliseconds to keep it.
var addScript = redis.NewScript(`
local total  = tonumber(redis.call('GET', KEYS[1]) or '0')
local seen   = tonumber(ARGV[1])
local amount = tonumber(ARGV[2])
if total < seen then
  amount = amount + seen - total
end
if amount > 0 then
  total = redis.call('INCRBY', KEYS[1], string.format('%.0f', amount))
  redis.call('PEXPIRE', KEYS[1], ARGV[3])
end
return total
`)

// keep is how long Redis holds a total: longer than any period.
const keep = 40 * 24 * time.Hour

// Add records what a team has spent and returns its total for this period. An
// amount of zero only asks for the total. The total is good even with an error,
// which says that it may lack what other instances have spent since.
func (l *Ledger) Add(ctx context.Context, team string, per Period, amount Amount) (Amount, error) {
	period := per.name(l.now())

	l.mu.Lock()
	acc := l.accounts[team]
	if acc == nil || acc.period != period {
		acc = &account{period: period}
		l.accounts[team] = acc
	}
	acc.owed += amount
	if l.client == nil {
		defer l.mu.Unlock()
		return acc.owed, nil
	}
	// Taken while the call is on its way, so that no other one sends it too.
	owed, seen := acc.owed, acc.shared
	acc.owed = 0
	l.mu.Unlock()

	total, err := addScript.Run(ctx, l.client, []string{"llmgw:budget:" + team + ":" + period},
		int64(seen), int64(owed), keep.Milliseconds()).Int64()

	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		acc.owed += owed
		return acc.shared + acc.owed, fmt.Errorf("adding to the budget: %w", err)
	}
	acc.shared = max(acc.shared, Amount(total))
	return acc.shared + acc.owed, nil
}

// Known returns the total of a team without asking Redis.
func (l *Ledger) Known(team string, per Period) Amount {
	l.mu.Lock()
	defer l.mu.Unlock()
	acc := l.accounts[team]
	if acc == nil || acc.period != per.name(l.now()) {
		return 0
	}
	return acc.shared + acc.owed
}

// Close releases the connection to Redis.
func (l *Ledger) Close() error {
	if l.client == nil {
		return nil
	}
	return l.client.Close()
}
