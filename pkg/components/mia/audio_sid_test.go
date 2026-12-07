package mia

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSidTestState returns a bare audio engine with every voice reset (silent)
// and the filter off.
func newSidTestState() *miaAudioState {
	a := &miaAudioState{masterVolume: miaAudioMasterVolumeDefault}
	for v := 0; v < miaAudioVoiceCount; v++ {
		a.resetVoiceState(v)
	}
	a.filter.update()
	return a
}

// sidTestVoice gates voice v at full level with the waveform and frequency
// (12.4 fixed-point Hz) given.
func sidTestVoice(a *miaAudioState, v int, waveform uint8, freqQ4 uint16) *miaAudioVoice {
	voice := &a.voices[v]
	voice.waveform = waveform
	voice.freqQ4 = freqQ4
	voice.phaseInc = miaAudioPhaseInc(freqQ4)
	voice.sustain = 15
	voice.adsr = miaADSRSustain
	voice.vol = miaAudioEnvMax
	voice.volume = 255
	voice.control = miaAudioControlGate
	return voice
}

// renderLeftRMS renders n samples after skipping settle samples and returns
// the left channel's RMS.
func renderLeftRMS(a *miaAudioState, settle, n int) float64 {
	for i := 0; i < settle; i++ {
		a.renderSampleLocked()
	}
	var sum float64
	for i := 0; i < n; i++ {
		left, _ := a.renderSampleLocked()
		sum += float64(left) * float64(left)
	}
	return math.Sqrt(sum / float64(n))
}

// TestEmulatedMiaAudioLayout3Defaults verifies the layout-3 additions after
// reset: MOD_SOURCE is the previous voice, the filter block is clear and its
// $F0 index spans it, and the whole-block index covers it.
func TestEmulatedMiaAudioLayout3Defaults(t *testing.T) {
	chip := newEmulatedMiaTestCircuit().chip

	assert.Equal(t, uint8(3), chip.memory[miaAudioHeaderOffset+miaAudioHeaderVersion])
	assert.Equal(t, uint32(0x12050), uint32(miaAudioFilterOffset))
	for v := 0; v < miaAudioVoiceCount; v++ {
		want := uint8((v + 3) % 4)
		assert.Equal(t, want, chip.memory[miaAudioVoiceOffset(v)+miaAudioVoiceModSource], "voice %d MOD_SOURCE byte", v)
		assert.Equal(t, want, chip.audio.voices[v].modSource, "voice %d engine mod source", v)
	}
	for i := uint32(0); i < miaAudioFilterSize; i++ {
		assert.Zero(t, chip.memory[miaAudioFilterOffset+i], "filter byte %d", i)
	}

	filter := chip.indexes[miaAudioIndexFilter]
	assert.Equal(t, uint32(miaAudioFilterOffset), filter.currentAddr)
	assert.Equal(t, uint32(miaAudioFilterOffset+miaAudioFilterSize), filter.limitAddr)
	assert.NotZero(t, filter.flags&(1<<miaIndexFlagWrap))
	assert.Equal(t, uint32(miaAudioStateOffset+0x60), chip.indexes[miaAudioIndexAll].limitAddr)
}

// TestEmulatedMiaAudioNoiseIsTheSIDsShiftRegister checks the noise against reSID's formulation of the SID's 23-bit LFSR and its output.
func TestEmulatedMiaAudioNoiseIsTheSIDsShiftRegister(t *testing.T) {
	voice := miaAudioVoice{lfsr: 0x7FFFFF}
	reg := uint32(0x7FFFFF)
	for i := 0; i < 5000; i++ {
		bit := ((reg >> 22) ^ (reg >> 17)) & 1
		reg = ((reg << 1) & 0x7FFFFF) | bit
		output := ((reg & 0x100000) >> 9) | ((reg & 0x040000) >> 8) | ((reg & 0x004000) >> 5) |
			((reg & 0x000800) >> 3) | ((reg & 0x000200) >> 2) | ((reg & 0x000020) << 1) |
			((reg & 0x000004) << 3) | ((reg & 0x000001) << 4)

		voice.clockLFSR()
		require.Equal(t, reg, voice.lfsr, "step %d register", i)
		require.Equal(t, uint8(output>>4), voice.noise8, "step %d output", i)
	}
}

// TestEmulatedMiaAudioNoiseClocks16TimesACycle verifies the noise takes a new
// value 16 times per oscillator cycle.
func TestEmulatedMiaAudioNoiseClocks16TimesACycle(t *testing.T) {
	a := newSidTestState()
	sidTestVoice(a, 0, miaAudioWaveNoise, 100*16) // 100 Hz, the only voice sounding
	last, n := int16(0), 0
	for i := 0; i < miaAudioSampleRate; i++ {
		left, _ := a.renderSampleLocked()
		if left != last {
			n++
		}
		last = left
	}
	assert.InDelta(t, 1600, n, 120, "about 16 new values a cycle at 100 Hz")
}

// TestEmulatedMiaAudioWaveforms checks the waveforms at fixed phases, alone
// and combined (the AND of their outputs).
func TestEmulatedMiaAudioWaveforms(t *testing.T) {
	tri := func(p uint8) uint8 {
		if p&0x80 != 0 {
			return ^p << 1
		}
		return p << 1
	}
	pulse := func(p, pw uint8) uint8 {
		if p >= pw {
			return 0xFF
		}
		return 0
	}
	sine := func(p uint8) uint8 {
		return uint8(math.Round(127.5 + math.Sin(math.Pi*2/256*float64(p))*127.5))
	}

	for _, p := range []uint8{0, 1, 0x3F, 0x7F, 0x80, 0xA5, 0xFF} {
		for _, tc := range []struct {
			waveform uint8
			want     uint8
		}{
			{miaAudioWaveSine, sine(p)},
			{miaAudioWaveTriangle, tri(p)},
			{miaAudioWaveSaw, p},
			{miaAudioWavePulse, pulse(p, 0x60)},
			{miaAudioWaveTriangle | miaAudioWaveSaw, tri(p) & p},
			{miaAudioWavePulse | miaAudioWaveSaw, pulse(p, 0x60) & p},
			{miaAudioWavePulse | miaAudioWaveTriangle, pulse(p, 0x60) & tri(p)},
			{miaAudioWaveSine | miaAudioWavePulse, sine(p) & pulse(p, 0x60)},
		} {
			voice := miaAudioVoice{waveform: tc.waveform, pulseWidth: 0x60, phase: uint32(p) << 24}
			got := voice.nextSample(0)
			assert.Equal(t, int8(int16(tc.want)-128), got, "waveform $%02X at phase $%02X", tc.waveform, p)
		}
	}

	// No waveform, or a reserved bit, is silent.
	for _, waveform := range []uint8{0, 0x01, 0x02, 0x04, miaAudioWaveSaw | 0x01} {
		voice := miaAudioVoice{waveform: waveform, phase: 0x40 << 24}
		assert.Zero(t, voice.nextSample(0), "waveform $%02X", waveform)
	}
}

// TestEmulatedMiaAudioHardSync verifies a SYNC voice's phase restarts exactly
// when its MOD_SOURCE's top phase bit rises, once per source cycle.
func TestEmulatedMiaAudioHardSync(t *testing.T) {
	a := newSidTestState()
	source := sidTestVoice(a, 1, miaAudioWavePulse, 100*16)
	synced := sidTestVoice(a, 0, miaAudioWaveSaw, 330*16)
	synced.modSource = 1
	synced.control |= miaAudioControlSync

	resets := 0
	for i := 0; i < miaAudioSampleRate; i++ {
		old := source.phase
		a.renderSampleLocked()
		if old&0x80000000 == 0 && source.phase&0x80000000 != 0 {
			resets++
			require.Zero(t, synced.phase, "sample %d: the source's top bit rose", i)
		} else {
			require.NotZero(t, synced.phase, "sample %d: no sync without the source's rise", i)
		}
	}
	assert.InDelta(t, 100, resets, 1, "one restart per source cycle at 100 Hz")
}

// TestEmulatedMiaAudioRingModulation verifies RING inverts a triangle while
// MOD_SOURCE's top phase bit is set.
func TestEmulatedMiaAudioRingModulation(t *testing.T) {
	for _, p := range []uint8{0x10, 0x70, 0x90, 0xF0} {
		plain := miaAudioVoice{waveform: miaAudioWaveTriangle, phase: uint32(p) << 24}
		ringed := plain
		ringed.control = miaAudioControlRing

		assert.Equal(t, plain.nextSample(0), ringed.nextSample(0x7FFFFFFF),
			"source low: no change at $%02X", p)
		folded := p << 1
		if p&0x80 == 0 {
			folded = ^p << 1
		}
		assert.Equal(t, int8(int16(folded)-128), ringed.nextSample(0x80000000),
			"source high: the triangle's fold flips at $%02X", p)
	}
}

// TestEmulatedMiaAudioFilterResponds verifies the filter passes and stops the
// frequencies its mode says, and silences routed voices with no mode.
func TestEmulatedMiaAudioFilterResponds(t *testing.T) {
	ratio := func(mode uint8, freqHz uint16) float64 {
		measure := func(route uint8) float64 {
			a := newSidTestState()
			sidTestVoice(a, 0, miaAudioWaveSaw, freqHz*16)
			a.filter.cutoff = 800
			a.filter.mode = mode
			a.filter.route = route
			a.filter.update()
			return renderLeftRMS(a, 4800, 9600)
		}
		return measure(1) / measure(0)
	}

	assert.Greater(t, ratio(miaAudioFilterModeLowPass, 100), 0.8, "low-pass keeps 100 Hz")
	assert.Less(t, ratio(miaAudioFilterModeLowPass, 4000), 0.25, "low-pass cuts 4 kHz")
	assert.Less(t, ratio(miaAudioFilterModeHighPass, 100), 0.4, "high-pass cuts 100 Hz")
	assert.Greater(t, ratio(miaAudioFilterModeHighPass, 4000), 0.8, "high-pass keeps 4 kHz")
	assert.Less(t, ratio(miaAudioFilterModeBandPass, 4000), 0.4, "band-pass cuts far above")
	assert.Zero(t, ratio(0, 1000), "routed with no mode: silent")
}

// TestEmulatedMiaAudioFilterResonanceStaysStable checks the filter at full
// resonance and the top cutoff stays bounded (no runaway).
func TestEmulatedMiaAudioFilterResonanceStaysStable(t *testing.T) {
	for _, cutoff := range []uint16{0, 30, 800, 12000, 20000, 0xFFFF} {
		a := newSidTestState()
		sidTestVoice(a, 0, miaAudioWavePulse, 440*16)
		a.filter.cutoff = cutoff
		a.filter.resonance = 255
		a.filter.mode = miaAudioFilterModeLowPass | miaAudioFilterModeBandPass | miaAudioFilterModeHighPass
		a.filter.route = 1
		a.filter.update()
		for i := 0; i < miaAudioSampleRate; i++ {
			a.renderSampleLocked()
			require.Less(t, abs32(a.filter.s1L), int32(1<<28), "cutoff %d: state 1 bounded", cutoff)
			require.Less(t, abs32(a.filter.s2L), int32(1<<28), "cutoff %d: state 2 bounded", cutoff)
		}
	}
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// TestEmulatedMiaAudioFilterLiveWriteThroughBus verifies writes through the $F0
// filter index and a voice's MOD_SOURCE byte reach the engine.
func TestEmulatedMiaAudioFilterLiveWriteThroughBus(t *testing.T) {
	circuit := silentAudioCircuit(t)
	chip := circuit.chip

	circuit.write(miaRegCmdTrigger, 0x60)
	require.True(t, chip.audioIsActive())

	circuit.write(miaRegIdxASelector, miaAudioIndexFilter)
	for _, b := range []uint8{0xE8, 0x03, 0x80, miaAudioFilterModeLowPass, 0x05} { // 1000 Hz, res 128, LP, voices 0 and 2
		circuit.write(miaRegIdxAPort, b)
	}
	circuit.write(miaRegIdxASelector, miaAudioIndexVoice2)
	for i := 0; i < miaAudioVoiceModSource; i++ {
		circuit.write(miaRegIdxAPort, chip.memory[miaAudioVoiceOffset(2)+uint32(i)])
	}
	circuit.write(miaRegIdxAPort, 0x00) // voice 2 driven by voice 0

	chip.DebugAudioFlush()
	chip.audio.mu.Lock()
	filter := chip.audio.filter
	modSource := chip.audio.voices[2].modSource
	chip.audio.mu.Unlock()

	assert.Equal(t, uint16(1000), filter.cutoff)
	assert.Equal(t, uint8(0x80), filter.resonance)
	assert.Equal(t, miaAudioFilterModeLowPass, filter.mode)
	assert.Equal(t, uint8(0x05), filter.route)
	assert.Equal(t, miaAudioFilterG[12]+(miaAudioFilterG[13]-miaAudioFilterG[12])*40/80, filter.g, "1000 Hz interpolates between 960 and 1040")
	assert.Equal(t, uint8(0), modSource)
	assert.Equal(t, uint8(0x05), chip.memory[miaAudioFilterOffset+miaAudioFilterRoute])
}

// TestEmulatedMiaAudioSeqKeepsSyncAndRing verifies the sequencer's notes and
// rests change only the gate: SYNC and RING stay as the program set them.
func TestEmulatedMiaAudioSeqKeepsSyncAndRing(t *testing.T) {
	chip := silentAudioCircuit(t).chip

	track := append(append(append(append([]byte{},
		seqNoteEvent(0xA000, 2)...),
		[]byte{miaSeqOpRest, 2, 0, 0}...),
		seqNoteEvent(0xB000, 2)...),
		miaSeqOpEnd)
	writeSeqTrack(chip, 0, track)
	chip.memory[miaAudioVoiceOffset(0)+miaAudioVoiceControl] = miaAudioControlSync | miaAudioControlRing

	chip.audioSeqLoadTrack(0)
	chip.audioSeqStart(1 << 0)
	chip.audioEnable()

	both := miaAudioControlSync | miaAudioControlRing
	renderTick(&chip.audio) // the first note
	assert.Equal(t, both|miaAudioControlGate|miaAudioControlResetPhase, chip.audio.voices[0].control)
	renderTick(&chip.audio)
	renderTick(&chip.audio) // the rest
	assert.Equal(t, both, chip.audio.voices[0].control)
	renderTick(&chip.audio)
	renderTick(&chip.audio) // the second note
	assert.Equal(t, both|miaAudioControlGate|miaAudioControlResetPhase, chip.audio.voices[0].control)
}

// TestEmulatedMiaAudioSeqSetModAndFilter verifies a track's SET_FILTER writes
// the shared filter and SET_MOD sets one voice's SYNC, RING, filter routing
// and MOD_SOURCE without touching the gate, then clears them again.
func TestEmulatedMiaAudioSeqSetModAndFilter(t *testing.T) {
	chip := silentAudioCircuit(t).chip

	track := append(append(append(append([]byte{},
		miaSeqOpSetFilter, 0xE8, 0x03, 0x80, miaAudioFilterModeLowPass, // 1000 Hz, resonance 128, low-pass
		miaSeqOpSetMod, miaAudioControlRing|miaSeqModFilter, 2),
		seqNoteEvent(0xA000, 4)...),
		miaSeqOpSetMod, miaAudioControlSync, 0), // mid-note: sync only, out of the filter
		seqNoteEvent(0xB000, 2)...)
	track = append(track, miaSeqOpEnd)
	writeSeqTrack(chip, 1, track)
	chip.memory[miaAudioFilterOffset+miaAudioFilterRoute] = 0x01 // voice 0 routed by the program

	chip.audioSeqLoadTrack(1)
	chip.audioSeqStart(1 << 1)
	chip.audioEnable()

	renderTick(&chip.audio) // SET_FILTER, SET_MOD and the first note
	a := &chip.audio
	assert.Equal(t, uint16(1000), a.filter.cutoff)
	assert.Equal(t, uint8(0x80), a.filter.resonance)
	assert.Equal(t, miaAudioFilterModeLowPass, a.filter.mode)
	assert.Equal(t, uint8(0x03), a.filter.route, "voice 1 joins voice 0 in the filter")
	assert.Equal(t, uint8(2), a.voices[1].modSource)
	assert.Equal(t, miaAudioControlRing|miaAudioControlGate|miaAudioControlResetPhase, a.voices[1].control)

	for i := 0; i < 4; i++ {
		renderTick(&chip.audio) // the second SET_MOD lands with the second note
	}
	assert.Equal(t, uint8(0x01), a.filter.route, "voice 1 leaves the filter, voice 0 stays")
	assert.Equal(t, uint8(0), a.voices[1].modSource)
	assert.Equal(t, miaAudioControlSync|miaAudioControlGate|miaAudioControlResetPhase, a.voices[1].control)

	chip.audioSeqService()
	assert.Equal(t, uint8(0x01), chip.memory[miaAudioFilterOffset+miaAudioFilterRoute], "RAM mirrors the route")
	assert.Equal(t, uint8(0xE8), chip.memory[miaAudioFilterOffset+miaAudioFilterCutoffL])
}
