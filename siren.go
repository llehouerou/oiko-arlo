package oikoarlo

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	arlo "github.com/llehouerou/go-arlo"

	"github.com/llehouerou/oiko/bridge"
)

// alarm is the key and kind of a base station's siren Function, and the key
// of its Capability that sounds it.
const alarm = "alarm"

const (
	// sirenFor is how long the siren sounds: the base stops it alone, the only
	// stop when the network is down.
	sirenFor    = 180 * time.Second
	sirenVolume = 4 // until a Command sets one
)

var volumes = [3]float64{1, 8, 1} // min, max, step

// sirenFunction is a base station's siren: Oiko shows an alarm Function as
// a siren. A Command may carry both, as state and brightness of a light.
var sirenFunction = bridge.Function{Key: alarm, Kind: alarm, Capabilities: []bridge.Capability{{
	Key: alarm, Label: "Siren", Type: bridge.Binary,
	Access: bridge.Access{Observable: true, Settable: true}, Category: bridge.Primary,
}, {
	Key: "volume", Label: "Volume", Type: bridge.Numeric, Min: &volumes[0], Max: &volumes[1], Step: &volumes[2],
	Access: bridge.Access{Observable: true, Settable: true}, Category: bridge.Primary,
}}}

// hasSiren is whether a base station model has a siren, as pyaarlo lists them.
func hasSiren(model string) bool {
	return strings.HasPrefix(model, "VMB400") || strings.HasPrefix(model, "VMB450")
}

// siren is what the Bridge keeps of a base station's siren. b.mu guards it.
type siren struct {
	volume int         // the latest asked, sounded by the next on
	off    *time.Timer // reports it silent once its duration has run
}

// sirenOf returns base's siren. Callers hold b.mu.
func (b *Bridge) sirenOf(base string) *siren {
	s := b.sirens[base]
	if s == nil {
		s = &siren{volume: sirenVolume}
		b.sirens[base] = s
	}
	return s
}

// sendSiren keeps a volume for the next on, and sounds or silences the
// siren. Only the base's answer reports it on or off: with no answer before
// ctx ends, its state stays unknown to Oiko.
func (b *Bridge) sendSiren(ctx context.Context, base string, values map[string]any) error {
	b.mu.Lock()
	s := b.sirenOf(base)
	if v, ok := values["volume"].(float64); ok {
		s.volume = int(math.Round(v))
		b.port.Report(base, []bridge.Reading{{Function: alarm, Capability: "volume", Data: float64(s.volume)}}, time.Now())
	}
	volume := s.volume
	b.mu.Unlock()
	on, ok := values[alarm].(bool)
	if !ok {
		return nil
	}
	var err error
	if on {
		err = b.client.SirenOn(ctx, base, sirenFor, volume)
	} else {
		err = b.client.SirenOff(ctx, base)
	}
	if err != nil {
		return fmt.Errorf("arlo: %w", err)
	}
	b.sounding(base, on)
	return nil
}

// sounding reports base's siren on or off, as the base said. On, it reports
// it off once sirenFor has run, unless the base says so first or sounds it
// anew, which restarts the count.
func (b *Bridge) sounding(base string, on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sirenOf(base)
	if s.off != nil {
		s.off.Stop()
		s.off = nil
	}
	if on {
		var t *time.Timer
		t = time.AfterFunc(sirenFor, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if s.off == t { // else stale: a newer on or off came
				s.off = nil
				b.port.Report(base, []bridge.Reading{{Function: alarm, Capability: alarm, Data: false}}, time.Now())
			}
		})
		s.off = t
	}
	b.port.Report(base, []bridge.Reading{{Function: alarm, Capability: alarm, Data: on}}, time.Now())
}

// reportVolumes reports the volume each siren of devices will sound at.
func (b *Bridge) reportVolumes(devices arlo.Devices) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range devices {
		if d.Type == "basestation" && hasSiren(d.Model) {
			b.port.Report(d.ID, []bridge.Reading{{Function: alarm, Capability: "volume", Data: float64(b.sirenOf(d.ID).volume)}}, time.Now())
		}
	}
}
