// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package stream

import (
	"sync/atomic"
	"testing"
	"time"
)

// A server of before 312 begins a connection for each farewell that finds none there. So it
// is told once if it talks to another connection than this one, and else not at all; one
// that knows a farewell is told more than once, for one may be lost.
func TestAFarewellOnlyToWhoKnowsOne(t *testing.T) {
	for _, tc := range []struct {
		name        string
		knows, gone bool
		least, most int64
	}{
		{"312, closed", true, false, 2, 1 << 20},
		{"310, closed", false, false, 0, 0},
		{"310, talking to another", false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var said atomic.Int64
			cl, _, _, _ := pair(t, pathSpec{rate: 1e8, delay: time.Millisecond}, func(c *Config) {
				c.Reads312 = func() bool { return tc.knows }
				if send := c.Send; c.Client {
					c.Send = func(path uint8, p []byte, filler bool) error {
						if IsFarewell(p) {
							said.Add(1)
						}
						return send(path, p, filler)
					}
				}
			})
			if tc.gone {
				cl.gone()
			} else {
				cl.Close()
			}
			select {
			case <-cl.Ended():
			case <-time.After(5 * time.Second):
				t.Fatal("it does not end")
			}
			if n := said.Load(); n < tc.least || n > tc.most {
				t.Fatalf("it said farewell %d times", n)
			}
		})
	}
}
