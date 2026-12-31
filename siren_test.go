package oikoarlo

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	arlo "github.com/llehouerou/go-arlo"

	"github.com/llehouerou/oiko/bridge/bridgetest"
)

// sirenCall is a SirenOn (on) or SirenOff the fake received: it waits for
// the test's answer, as go-arlo waits for the base's, until ctx ends.
type sirenCall struct {
	base   string
	on     bool
	d      time.Duration
	volume int
	answer chan error
}

func (f fakeClient) SirenOn(ctx context.Context, base string, d time.Duration, volume int) error {
	return f.siren(ctx, sirenCall{base, true, d, volume, make(chan error)})
}

func (f fakeClient) SirenOff(ctx context.Context, base string) error {
	return f.siren(ctx, sirenCall{base: base, answer: make(chan error)})
}

func (f fakeClient) siren(ctx context.Context, c sirenCall) error {
	f.sirens <- c
	select {
	case err := <-c.answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestSiren sounds BASE's siren through Oiko's Commands: the volume is kept
// for the next on, only the base's answer reports the siren on or off, the
// latest on's duration silences it, and an error or no answer fails the
// Command.
func TestSiren(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sirens := make(chan sirenCall)
		h, emit := home(t, fakeClient{sirens: sirens})
		command := func(values map[string]any) chan error {
			done := make(chan error, 1)
			go func() { done <- h.Command("BASE", alarm, values) }()
			return done
		}
		receive := func(on bool, volume int) sirenCall {
			t.Helper()
			c := <-sirens
			want := sirenCall{base: "BASE", on: on}
			if on {
				want.d, want.volume = sirenFor, volume
			}
			if got := (sirenCall{c.base, c.on, c.d, c.volume, nil}); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			return c
		}
		answer := func(on bool, volume int, err error) { receive(on, volume).answer <- err }
		value := func(capability string) any { v, _ := h.Value("BASE", alarm, capability); return v.Data }
		noCall := func(why string) {
			t.Helper()
			synctest.Wait()
			select {
			case c := <-sirens:
				t.Errorf("%s: sent %+v", why, c)
			default:
			}
		}

		if value("volume") != 4.0 || value(alarm) != nil {
			t.Errorf("at start: volume %v, alarm %v; want 4, unknown", value("volume"), value(alarm))
		}
		if err := <-command(map[string]any{"volume": 6.0}); err != nil || value("volume") != 6.0 {
			t.Errorf("volume alone: %v, volume %v", err, value("volume"))
		}
		noCall("volume alone")

		r := command(map[string]any{alarm: true})
		answer(true, 6, nil)
		if err := <-r; err != nil || value(alarm) != true {
			t.Errorf("on: %v, alarm %v", err, value(alarm))
		}
		r = command(map[string]any{alarm: false})
		answer(false, 0, errors.New("refused"))
		if err := <-r; !errors.Is(err, bridgetest.ErrFailed) || value(alarm) != true {
			t.Errorf("off refused: %v, alarm %v", err, value(alarm))
		}

		// A new on restarts the duration: the first one's ends silently.
		time.Sleep(100 * time.Second)
		r = command(map[string]any{alarm: true, "volume": 2.0})
		answer(true, 2, nil)
		<-r
		time.Sleep(sirenFor - time.Second)
		synctest.Wait()
		if value(alarm) != true {
			t.Error("silenced by the first on's duration")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if value(alarm) != false {
			t.Error("sounding past its duration")
		}

		r = command(map[string]any{alarm: true})
		answer(true, 2, nil)
		<-r
		// The base announces each change twice.
		emit(arlo.Siren{ID: "BASE", On: true}, arlo.Siren{ID: "BASE", On: true})
		if value(alarm) != true {
			t.Error("silent while the base says it sounds")
		}
		emit(arlo.Siren{ID: "BASE", On: false}, arlo.Siren{ID: "BASE", On: false})
		if value(alarm) != false {
			t.Error("sounding after the base said it stopped")
		}

		r = command(map[string]any{alarm: true})
		answer(true, 2, errors.New("refused"))
		if err := <-r; !errors.Is(err, bridgetest.ErrFailed) || value(alarm) != false {
			t.Errorf("on refused: %v, alarm %v", err, value(alarm))
		}
		r = command(map[string]any{alarm: true})
		receive(true, 2) // never answered
		if err := <-r; err == nil || value(alarm) != false {
			t.Errorf("on unanswered: %v, alarm %v", err, value(alarm))
		}
		synctest.Wait() // its Send ends with the Command: its failure must not hit the next one

		// Oiko holds an off while the on is still waiting for the base,
		// then sends it: the siren ends silent.
		r = command(map[string]any{alarm: true})
		on := receive(true, 2)
		off := command(map[string]any{alarm: false})
		noCall("off while on waits")
		on.answer <- nil
		answer(false, 0, nil)
		if err := <-off; err != nil || value(alarm) != false {
			t.Errorf("off after on: %v, alarm %v", err, value(alarm))
		}
		<-r // superseded

		r = make(chan error, 1)
		go func() { r <- h.Command("BASE", "arming", map[string]any{"mode": "armAway"}) }()
		synctest.Wait()
		emit(arlo.ModeChanged{Mode: arlo.ArmAway})
		if err := <-r; err != nil {
			t.Errorf("mode: %v", err)
		}

		if fns := describe(arlo.Device{Type: "basestation", Model: "VMB5000"}).Functions; len(fns) != 1 {
			t.Errorf("a base with no siren has %d Functions", len(fns))
		}
	})
}
