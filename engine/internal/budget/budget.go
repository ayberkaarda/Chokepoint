// Package budget implements the rolling-window token budget that caps
// retries and hedged requests as a fraction of a route's traffic.
//
// Every request the budget is fed with deposits Ratio of a token; every
// retry (or hedge) withdraws a whole one. A withdrawal is allowed only while
// the withdrawals of the trailing Window stay within Ratio times the
// deposits of that window plus a reserve of MinPerSecond per second of the
// window. That is the Finagle retry budget, with Envoy's minimum as the
// reserve: when the upstream fails, deposits dry up (the proxy feeds the
// retry budget with successful requests only) and retries fall back to the
// small reserve instead of multiplying the load on a failing upstream.
//
// The window is made of W one-second slots, so it slides in whole seconds.
// What is guaranteed, exactly:
//
//   - At every granted withdrawal, the withdrawals in the W slots ending
//     with it (itself included) are at most Ratio × the deposits in those
//     slots + MinPerSecond × W. This is the check TryWithdraw makes.
//   - Hence, for any W slots [s, s+W), the withdrawals in them are at most
//     Ratio × the deposits in the 2W−1 slots [s−W+1, s+W) + MinPerSecond × W:
//     the last withdrawal of the window was checked against a window that
//     covers every earlier one. Deposits age out before the withdrawals they
//     paid for, so a window looked at later can show withdrawals and no
//     deposits; over a long run the share stays Ratio plus the reserve's.
package budget

import (
	"sync"
	"time"
)

// DefaultWindow is the rolling window of New.
const DefaultWindow = 10 * time.Second

// epsilon absorbs float rounding in Ratio × deposits (0.1 × 30 is
// 3.0000000000000004, which must still allow the third withdrawal, while
// 0.1 × 29 must not allow it).
const epsilon = 1e-9

// Budget is safe for concurrent use.
type Budget struct {
	ratio   float64
	reserve float64 // MinPerSecond × window seconds
	now     func() time.Time
	mu      sync.Mutex
	slots   []slot
}

type slot struct {
	sec         int64 // Unix second the slot holds; stale slots are reset on use
	deposits    int64
	withdrawals int64
}

// Option configures a Budget.
type Option func(*Budget)

// WithClock sets the time source (tests).
func WithClock(now func() time.Time) Option { return func(b *Budget) { b.now = now } }

// New returns a budget that allows withdrawals of up to ratio per deposit
// plus minPerSecond per second over a rolling window of DefaultWindow.
func New(ratio float64, minPerSecond int, opts ...Option) *Budget {
	return NewWindow(ratio, minPerSecond, DefaultWindow, opts...)
}

// NewWindow is New with a window of the given length, rounded up to whole
// seconds (at least one).
func NewWindow(ratio float64, minPerSecond int, window time.Duration, opts ...Option) *Budget {
	secs := max(int64((window+time.Second-1)/time.Second), 1)
	b := &Budget{
		ratio:   ratio,
		reserve: float64(minPerSecond) * float64(secs),
		now:     time.Now,
		slots:   make([]slot, secs),
	}
	for _, o := range opts {
		o(b)
	}
	for i := range b.slots {
		b.slots[i].sec = -1
	}
	return b
}

// cur returns the slot of the current second, reset when it held an older
// second. The caller holds mu.
func (b *Budget) cur() (*slot, int64) {
	sec := b.now().Unix()
	n := int64(len(b.slots))
	s := &b.slots[((sec%n)+n)%n]
	if s.sec != sec {
		*s = slot{sec: sec}
	}
	return s, sec
}

// Deposit feeds the budget with one request.
func (b *Budget) Deposit() {
	b.mu.Lock()
	s, _ := b.cur()
	s.deposits++
	b.mu.Unlock()
}

// TryWithdraw takes one token and reports whether the budget allowed it.
func (b *Budget) TryWithdraw() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, sec := b.cur()
	dep, wd := b.sums(sec)
	if float64(wd+1) > b.ratio*float64(dep)+b.reserve+epsilon {
		return false
	}
	s.withdrawals++
	return true
}

// Balance returns the deposits and withdrawals of the current window.
func (b *Budget) Balance() (deposits, withdrawals int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sums(b.now().Unix())
}

func (b *Budget) sums(sec int64) (dep, wd int64) {
	oldest := sec - int64(len(b.slots)) + 1
	for i := range b.slots {
		if s := &b.slots[i]; s.sec >= oldest && s.sec <= sec {
			dep += s.deposits
			wd += s.withdrawals
		}
	}
	return dep, wd
}
