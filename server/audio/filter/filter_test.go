package filter

import (
	"math"
	"slices"
	"testing"
)

const testSampleRate = 48000

func sineSamples(freq float64, amplitude float64, frames int) []int16 {
	samples := make([]int16, frames*2)
	for i := range frames {
		v := amplitude * math.Sin(2*math.Pi*freq*float64(i)/testSampleRate)
		samples[i*2] = int16(v)
		samples[i*2+1] = int16(v)
	}
	return samples
}

func dcSamples(value int16, frames int) []int16 {
	samples := make([]int16, frames*2)
	for i := range samples {
		samples[i] = value
	}
	return samples
}

func rms(samples []int16) float64 {
	var sum float64
	for _, v := range samples {
		f := float64(v)
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func energy(samples []int16) float64 {
	var sum float64
	for _, v := range samples {
		f := float64(v)
		sum += f * f
	}
	return sum
}

func TestResolvedTimescale(t *testing.T) {
	tests := []struct {
		name      string
		filters   Filters
		wantSpeed float64
		wantPitch float64
	}{
		{"none", Filters{}, 1.0, 1.0},
		{"nightcore", Filters{Enabled: []Type{Nightcore}}, 1.3, 1.3},
		{"vaporwave", Filters{Enabled: []Type{Vaporwave}}, 0.8, 0.8},
		{"both", Filters{Enabled: []Type{Nightcore, Vaporwave}}, 1.04, 1.04},
		{"speed", Filters{Speed: 2.0}, 2.0, 1.0},
		{"pitch", Filters{Pitch: 1.5}, 1.0, 1.5},
		{"nightcore + speed", Filters{Enabled: []Type{Nightcore}, Speed: 1.1}, 1.43, 1.3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			speed, pitch := tt.filters.resolvedTimescale()
			if math.Abs(speed-tt.wantSpeed) > 1e-9 || math.Abs(pitch-tt.wantPitch) > 1e-9 {
				t.Fatalf("speed/pitch = %v/%v, want %v/%v", speed, pitch, tt.wantSpeed, tt.wantPitch)
			}
		})
	}
}

func TestProcessNoFiltersIsIdentity(t *testing.T) {
	p := NewProcessor(&Filters{}, testSampleRate)

	samples := sineSamples(440, 8000, 960)
	original := slices.Clone(samples)
	p.Process(samples)

	if !slices.Equal(samples, original) {
		t.Fatal("empty filters changed samples")
	}
}

func TestTremoloModulatesAmplitude(t *testing.T) {
	p := NewProcessor(&Filters{Enabled: []Type{Tremolo}}, testSampleRate)

	// One second of DC covers the 4Hz modulation cycle several times; the
	// modulation range [0.4, 1.0] maps 10000 to [4000, 10000].
	samples := dcSamples(10000, 50*960)
	p.Process(samples)

	var minV, maxV = int(32767), int(-32768)
	for _, v := range samples {
		minV = min(minV, int(v))
		maxV = max(maxV, int(v))
	}

	if maxV < 9500 || maxV > 10000 {
		t.Fatalf("max = %d, want ~10000", maxV)
	}
	if minV < 3800 || minV > 4200 {
		t.Fatalf("min = %d, want ~4000", minV)
	}
}

func TestLowPassAttenuatesHighs(t *testing.T) {
	p := NewProcessor(&Filters{Enabled: []Type{LowPass}}, testSampleRate)

	// The one-pole smoother cuts off near 380Hz: 100Hz passes, 4kHz is
	// attenuated by roughly 20dB.
	low := sineSamples(100, 10000, testSampleRate)
	high := sineSamples(4000, 10000, testSampleRate)
	p.Process(low)
	p.Process(high)

	// Measure only the settled tail; the smoother starts from silence.
	lowRms := rms(low[len(low)/2:])
	highRms := rms(high[len(high)/2:])

	if highRms > lowRms/5 {
		t.Fatalf("high rms %v, want < low rms %v / 5", highRms, lowRms)
	}
}

func TestVibratoPreservesConstantSignal(t *testing.T) {
	p := NewProcessor(&Filters{Enabled: []Type{Vibrato}}, testSampleRate)

	// Delaying a constant signal by any amount yields the same signal, so
	// the interpolated delay must not distort DC.
	samples := dcSamples(5000, 10*960)
	original := slices.Clone(samples)
	p.Process(samples)

	if !slices.Equal(samples, original) {
		t.Fatal("vibrato changed a constant signal")
	}
}

func TestVibratoAffectsVaryingSignal(t *testing.T) {
	p := NewProcessor(&Filters{Enabled: []Type{Vibrato}}, testSampleRate)

	samples := sineSamples(440, 8000, 960)
	original := slices.Clone(samples)
	p.Process(samples)

	if slices.Equal(samples, original) {
		t.Fatal("vibrato left a varying signal untouched")
	}
}

func TestRotationConservesEnergy(t *testing.T) {
	p := NewProcessor(&Filters{Enabled: []Type{Rotation}}, testSampleRate)

	// Mono content panned around the stereo field conserves L²+R².
	samples := dcSamples(8000, 125*960) // 2.5s = half of the 0.2Hz cycle
	inputEnergy := energy(samples)
	p.Process(samples)
	outputEnergy := energy(samples)

	if math.Abs(outputEnergy-inputEnergy)/inputEnergy > 0.02 {
		t.Fatalf("energy %v -> %v, want conserved within 2%%", inputEnergy, outputEnergy)
	}

	// Half a cycle must move the pan well away from center at some point.
	var maxDiff int
	for i := 0; i < len(samples); i += 2 {
		maxDiff = max(maxDiff, abs(int(samples[i])-int(samples[i+1])))
	}
	if maxDiff < 4000 {
		t.Fatalf("max L/R difference = %d, want rotation to pan", maxDiff)
	}
}

func TestClampPreventsWraparound(t *testing.T) {
	p := NewProcessor(&Filters{Enabled: []Type{Rotation}}, testSampleRate)

	// Full-scale mono: rotation's sqrt(2) gain would overflow int16 (and
	// wrap to the opposite sign) without clamping.
	positive := dcSamples(32767, 250*960) // 5s = one full rotation cycle
	negative := dcSamples(-32768, 250*960)
	p.Process(positive)
	p.Process(negative)

	for i, v := range positive {
		if v < 0 {
			t.Fatalf("positive input wrapped negative at %d: %d", i, v)
		}
	}
	for i, v := range negative {
		if v > 0 {
			t.Fatalf("negative input wrapped positive at %d: %d", i, v)
		}
	}
}

func TestFiltersValidateAndEmpty(t *testing.T) {
	if err := (&Filters{Enabled: []Type{Tremolo, LowPass}}).Validate(); err != nil {
		t.Fatalf("valid filters rejected: %v", err)
	}
	if err := (&Filters{Enabled: []Type{Type(200)}}).Validate(); err == nil {
		t.Fatal("unknown filter type accepted")
	}

	var nilFilters *Filters
	if !nilFilters.IsEmpty() {
		t.Fatal("nil filters should be empty")
	}
	if !(&Filters{}).IsEmpty() {
		t.Fatal("zero filters should be empty")
	}
	if nilFilters.Normalize() != nil {
		t.Fatal("nil filters should normalize to nil")
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
