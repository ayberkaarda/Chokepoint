package budget

import (
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newClock() *clock { return &clock{t: time.Unix(1_700_000_000, 0)} }

func TestRatioAndReserve(t *testing.T) {
	c := newClock()
	b := New(0.1, 0, WithClock(c.now))
	if b.TryWithdraw() {
		t.Fatal("withdrawal allowed with no deposits and no reserve")
	}
	for range 29 {
		b.Deposit()
	}
	got := 0
	for b.TryWithdraw() {
		got++
	}
	if got != 2 {
		t.Errorf("29 deposits at 10%% allowed %d withdrawals, want 2", got)
	}
	b.Deposit() // 30 deposits: the third one is allowed despite float rounding
	if !b.TryWithdraw() {
		t.Error("30 deposits at 10% did not allow a third withdrawal")
	}

	r := New(0.1, 2, WithClock(c.now)) // reserve: 2/s over 10s
	got = 0
	for r.TryWithdraw() {
		got++
	}
	if got != 20 {
		t.Errorf("reserve allowed %d, want 20", got)
	}
}

func TestWindowSlides(t *testing.T) {
	c := newClock()
	b := New(0.5, 0, WithClock(c.now))
	for range 10 {
		b.Deposit()
	}
	for range 5 {
		if !b.TryWithdraw() {
			t.Fatal("withdrawal refused within the budget")
		}
	}
	if b.TryWithdraw() {
		t.Fatal("withdrawal allowed over the budget")
	}
	c.advance(9 * time.Second)
	if b.TryWithdraw() {
		t.Fatal("the deposits and withdrawals of 9s ago still count: no room")
	}
	c.advance(time.Second) // the first second leaves the window
	if b.TryWithdraw() {
		t.Fatal("no deposits in the window: withdrawal must be refused")
	}
	if d, w := b.Balance(); d != 0 || w != 0 {
		t.Errorf("balance after the window = %d, %d", d, w)
	}
	b.Deposit()
	b.Deposit()
	if !b.TryWithdraw() || b.TryWithdraw() {
		t.Error("fresh window: want exactly one withdrawal for two deposits at 50%")
	}
}

// TestPropertyNeverExceedsBudget drives random deposits, withdrawals and
// clock steps and checks the invariant against an independent log of what
// was granted: in the window ending at every granted withdrawal, granted
// withdrawals ≤ ratio × deposits + reserve.
func TestPropertyNeverExceedsBudget(t *testing.T) {
	for seed := range uint64(200) {
		rng := rand.New(rand.NewPCG(seed, seed*7+1))
		c := newClock()
		ratio := []float64{0.01, 0.05, 0.1, 0.2, 0.5, 1}[rng.IntN(6)]
		minPS := rng.IntN(4)
		window := time.Duration(1+rng.IntN(10)) * time.Second
		b := NewWindow(ratio, minPS, window, WithClock(c.now))
		secs := int64(window / time.Second)
		type ev struct {
			sec     int64
			deposit bool
		}
		var log []ev
		for range 3000 {
			switch k := rng.IntN(10); {
			case k < 6:
				b.Deposit()
				log = append(log, ev{c.t.Unix(), true})
			case k < 9:
				if !b.TryWithdraw() {
					continue
				}
				log = append(log, ev{c.t.Unix(), false})
				now := c.t.Unix()
				var dep, wd int64
				for _, e := range log {
					if e.sec > now-secs && e.sec <= now {
						if e.deposit {
							dep++
						} else {
							wd++
						}
					}
				}
				if limit := ratio*float64(dep) + float64(int64(minPS)*secs) + epsilon; float64(wd) > limit {
					t.Fatalf("seed %d: %d withdrawals in the window, limit %.3f (ratio %v, deposits %d, reserve %d/s × %ds)",
						seed, wd, limit, ratio, dep, minPS, secs)
				}
			default:
				c.advance(time.Duration(rng.IntN(1500)) * time.Millisecond)
			}
		}
		// The any-window bound: withdrawals in any W slots ≤ ratio ×
		// deposits in the 2W−1 slots ending with them + reserve.
		if len(log) == 0 {
			continue
		}
		first, last := log[0].sec, log[len(log)-1].sec
		for s := first - secs; s <= last; s++ {
			var dep, wd int64
			for _, e := range log {
				switch {
				case !e.deposit && e.sec >= s && e.sec < s+secs:
					wd++
				case e.deposit && e.sec > s-secs && e.sec < s+secs:
					dep++
				}
			}
			if limit := ratio*float64(dep) + float64(int64(minPS)*secs) + epsilon; float64(wd) > limit {
				t.Fatalf("seed %d: window from %d: %d withdrawals, limit %.3f", seed, s, wd, limit)
			}
		}
	}
}

// TestLaterWindowCanOutliveDeposits pins the documented limit of the
// guarantee: deposits age out before the withdrawals they paid for.
func TestLaterWindowCanOutliveDeposits(t *testing.T) {
	c := newClock()
	b := New(0.1, 0, WithClock(c.now))
	for range 100 {
		b.Deposit()
	}
	c.advance(9 * time.Second)
	for range 10 {
		if !b.TryWithdraw() {
			t.Fatal("withdrawal within the budget refused")
		}
	}
	if b.TryWithdraw() {
		t.Fatal("11th withdrawal allowed")
	}
	c.advance(time.Second)
	if d, w := b.Balance(); d != 0 || w != 10 {
		t.Errorf("balance %d, %d: want the deposits gone and the withdrawals still counted", d, w)
	}
	if b.TryWithdraw() {
		t.Error("withdrawal allowed with no deposits in the window")
	}
}

// TestPropertyLongRunRatio checks the end-to-end claim: under a steady
// stream of requests, the share of retries over a long run stays within
// ratio plus the reserve's share.
func TestPropertyLongRunRatio(t *testing.T) {
	c := newClock()
	const rps, ratio, minPS, seconds = 200, 0.1, 2, 120
	b := New(ratio, minPS, WithClock(c.now))
	var requests, retries int
	for range seconds {
		for range rps {
			c.advance(time.Second / rps)
			requests++
			b.Deposit()
			// Every request wants two retries: a fully failing upstream
			// would see three times the load without a budget.
			for range 2 {
				if b.TryWithdraw() {
					retries++
				}
			}
		}
	}
	share := float64(retries) / float64(requests)
	if limit := ratio + float64(minPS)/rps + 0.001; share > limit {
		t.Errorf("retries/requests = %.4f, limit %.4f", share, limit)
	}
	if share < ratio*0.9 {
		t.Errorf("retries/requests = %.4f: the budget should be used up to about %.2f", share, ratio)
	}
}

func TestConcurrentUse(t *testing.T) {
	b := New(0.1, 0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				b.Deposit()
				if b.TryWithdraw() {
					mu.Lock()
					granted++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	// All 8000 deposits fall within one or two windows of wall time.
	if granted > 800 {
		t.Errorf("granted %d withdrawals for 8000 deposits at 10%%", granted)
	}
}
