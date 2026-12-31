package budget

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(time.DateTime, s)
	if err != nil {
		panic(err)
	}
	return t
}

func add(t *testing.T, l *Ledger, team string, per Period, amount Amount) Amount {
	t.Helper()
	total, err := l.Add(context.Background(), team, per, amount)
	if err != nil {
		t.Fatal(err)
	}
	return total
}

func TestPeriod_Ends(t *testing.T) {
	now := at("2026-12-31 23:59:59")
	next := at("2027-01-01 00:00:00")
	for _, per := range []Period{Day, Month} {
		if got := per.Ends(now); !got.Equal(next) {
			t.Errorf("%s ends %v, want %v", per, got, next)
		}
	}
	if got := Month.Ends(at("2026-12-01 00:00:00")); !got.Equal(next) {
		t.Errorf("the month ends %v, want %v", got, next)
	}
}

func TestLedger_CountsEachTeamAndPeriod(t *testing.T) {
	now := at("2026-12-30 10:00:00")
	l := NewMemory()
	l.now = func() time.Time { return now }

	add(t, l, "daily", Day, 5)
	add(t, l, "monthly", Month, 7)
	if got := add(t, l, "daily", Day, 5); got != 10 {
		t.Errorf("daily = %d, want 10", got)
	}

	now = at("2026-12-31 00:00:00")
	if got := l.Known("daily", Day); got != 0 {
		t.Errorf("the total of yesterday is still there: %d", got)
	}
	if got := add(t, l, "daily", Day, 1); got != 1 {
		t.Errorf("daily = %d on a new day, want 1", got)
	}
	if got := add(t, l, "monthly", Month, 1); got != 8 {
		t.Errorf("monthly = %d, want 8", got)
	}
}

// shared returns two instances on one real Redis, which CI has.
func shared(t *testing.T) (*Ledger, *Ledger, string) {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		url = "redis://localhost:6379/0"
	}
	var both [2]*Ledger
	for i := range both {
		l, err := NewRedis(context.Background(), url)
		if err != nil {
			t.Skipf("no Redis at %s (%v)", url, err)
		}
		both[i] = l
		t.Cleanup(func() { _ = l.Close() })
	}
	team := t.Name() + time.Now().Format(time.RFC3339Nano)
	return both[0], both[1], team
}

func forget(t *testing.T, l *Ledger, team string) {
	t.Helper()
	key := "llmgw:budget:" + team + ":" + Month.name(time.Now())
	if n, err := l.client.Del(context.Background(), key).Result(); err != nil || n != 1 {
		t.Fatalf("deleting the total: %d, %v", n, err)
	}
}

func TestRedis_InstancesShareTheTotal(t *testing.T) {
	a, b, team := shared(t)
	var wg sync.WaitGroup
	for _, l := range []*Ledger{a, b} {
		for range 50 {
			wg.Go(func() { _, _ = l.Add(context.Background(), team, Month, 3) })
		}
	}
	wg.Wait()
	for _, l := range []*Ledger{a, b} {
		if got := add(t, l, team, Month, 0); got != 300 {
			t.Errorf("total = %d, want 300", got)
		}
	}
}

func TestRedis_GetsTheTotalBackAfterLosingIt(t *testing.T) {
	a, b, team := shared(t)
	add(t, a, team, Month, 100)
	add(t, b, team, Month, 20)
	forget(t, a, team)

	// a last saw 100 and b 120. Whoever comes first, the total ends up right.
	if got := add(t, a, team, Month, 1); got != 101 {
		t.Errorf("total for a = %d, want 101", got)
	}
	if got := add(t, b, team, Month, 0); got != 120 {
		t.Errorf("total for b = %d, want 120", got)
	}
}

func TestRedis_CountsWhileItIsDown(t *testing.T) {
	a, b, team := shared(t)
	add(t, a, team, Month, 100)

	down, cancel := context.WithCancel(context.Background())
	cancel()
	for i, want := range []Amount{105, 110} {
		got, err := a.Add(down, team, Month, 5)
		if err == nil {
			t.Fatal("no error with Redis out of reach")
		}
		if got != want {
			t.Errorf("total %d = %d, want %d", i, got, want)
		}
	}
	if got := add(t, a, team, Month, 0); got != 110 {
		t.Errorf("total once it is back = %d, want 110", got)
	}
	if got := add(t, b, team, Month, 0); got != 110 {
		t.Errorf("the other instance sees %d, want 110", got)
	}
}
