package lab

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Load is a stream of visits that start at a fixed rate. Lab.Load starts one.
type Load struct {
	l       *Lab
	running sync.WaitGroup
	stop    func() // starts no more visits

	mu       sync.Mutex
	visits   int            // how many have started
	outcomes map[string]int // the answers by status and code
	slowest  []timedAnswer  // the slowest answers, the slowest first
}

type timedAnswer struct {
	took   time.Duration
	answer string
}

// Load starts visit, with a new client each time, rate times a second for d. It
// returns at once, so that the scenario can break something meanwhile. Call Wait
// before the scenario ends.
//
// A visit starts on time whether or not the earlier ones have ended, so a system
// that slows down gets more requests at once.
//
// When a method such as MustBeDone fails, it ends its visit, and the test fails.
// The answers are checked as in any scenario. A slow answer doesn't fail the
// test, because the times depend on the machine.
func (l *Lab) Load(rate int, d time.Duration, visit func(c *Client)) *Load {
	l.Helper()
	if l.bubble {
		l.Fatal("lab: a Bubble has no Load")
	}
	stopped := make(chan struct{})
	load := &Load{l: l, stop: sync.OnceFunc(func() { close(stopped) }), outcomes: map[string]int{}}
	l.timeline.note("a load of %d visits a second starts, for %s", rate, d)
	start := time.Now()
	load.running.Go(func() {
		for n := range int(d.Seconds() * float64(rate)) {
			select {
			case <-time.After(time.Until(start.Add(time.Duration(n) * time.Second / time.Duration(rate)))):
			case <-stopped:
				return
			}
			load.mu.Lock()
			load.visits++
			load.mu.Unlock()
			load.running.Go(func() {
				c := l.Client()
				c.load = load
				visit(c)
			})
		}
	})
	l.Cleanup(func() {
		load.stop()
		load.running.Wait()
	})
	return load
}

// End starts no more visits, although d hasn't passed, and then does what Wait
// does. Use it when the load has to last as long as something else.
func (load *Load) End() {
	load.l.Helper()
	load.stop()
	load.Wait()
}

// Wait waits until every visit has ended, and logs what the clients got.
func (load *Load) Wait() {
	load.l.Helper()
	load.running.Wait()
	load.mu.Lock()
	defer load.mu.Unlock()
	var text strings.Builder
	fmt.Fprintf(&text, "%d visits got these answers:", load.visits)
	for _, outcome := range slices.Sorted(maps.Keys(load.outcomes)) {
		fmt.Fprintf(&text, "\n  %6d × %s", load.outcomes[outcome], outcome)
	}
	text.WriteString("\nthe slowest:")
	for _, slow := range load.slowest {
		fmt.Fprintf(&text, "\n  %6s %s", slow.took.Round(time.Millisecond), slow.answer)
	}
	load.l.Log(text.String())
}

// Answers returns how many answers had a status.
func (load *Load) Answers(status int) int {
	load.mu.Lock()
	defer load.mu.Unlock()
	total := 0
	for outcome, n := range load.outcomes {
		if strings.HasPrefix(outcome, fmt.Sprintf("%d ", status)) {
			total += n
		}
	}
	return total
}

// count adds an answer, which took so long to arrive.
func (load *Load) count(a *Answer, took time.Duration) {
	outcome := fmt.Sprintf("%d %s", a.Status, a.Code)
	if a.err != nil {
		outcome = "no answer"
	}
	load.mu.Lock()
	defer load.mu.Unlock()
	load.outcomes[outcome]++
	load.slowest = append(load.slowest, timedAnswer{took, a.String()})
	slices.SortFunc(load.slowest, func(a, b timedAnswer) int { return cmp.Compare(b.took, a.took) })
	load.slowest = load.slowest[:min(3, len(load.slowest))]
}
