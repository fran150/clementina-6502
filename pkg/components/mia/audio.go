package mia

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// This file ports the Pico MIA PWM PSG audio subsystem (firmware
// src/mia/audio/audio.{c,h}) to the emulator. The 6502-facing behavior is
// reproduced exactly: the audio RAM block at $12000, the layout-version-3
// voice/header/filter register layout (16-byte voice records with MOD_SOURCE,
// header AUDIO_VOLUME master and per-voice VOLUME, the filter block at $12050),
// the $E6-$F0 audio indexes, commands $60-$62, the MIA_STAT_AUDIO_ACTIVE
// status bit, and the 4-voice oscillator (with combinable waveforms, hard
// sync and ring modulation), ADSR, volume, pan, filter and mix engine, in the
// same integer arithmetic, so it renders the firmware's samples.
//
// Rates. The firmware's PWM IRQ mixes one output sample at miaAudioSampleRate
// (48 kHz); every miaAudioSamplesPerTick-th sample is also a control tick at
// miaAudioTickRate (24 kHz), where the write queue drains and the sequencer and
// envelopes step. Sequencer durations, the header RATE field and seqClock count
// ticks; the render cursor, write stamps and the host device count samples.
//
// Output stage - the one platform-specific divergence. On real hardware a
// separate 48 kHz PWM IRQ (core 0) drains a small queue of register writes made
// by the 6502 (core 1) on each tick and mixes one sample per interrupt; the
// cores and the audio clock are independent silicon that never fall behind. The
// emulator's oto callback is a goroutine that CAN be starved by the busy-spin
// timing loop.
//
// So each audio-block write is time-stamped with WALL-CLOCK time:
// audioCore1OnWrite (CPU-Tick goroutine) stamps it with time.Since(audioEpoch)
// expressed in audio samples and queues it. miaAudioReader.Read - the oto
// callback - renders exactly the frames oto asks for, continuously, applying
// each queued write when the render advances past its due sample. Read advances
// its render cursor by exactly one sample per frame and oto pulls frames at the
// real device rate, so the render cursor also tracks wall-clock: the write
// timeline and the render timeline are the same clock and cannot drift apart
// (an earlier CPU-cycle-derived stamp drifted against oto's real-time rate, and
// the catch-up path then burst the backlog and dropped short notes). A callback
// that stalls and then catches up therefore spreads the backlog across the
// samples it renders instead of collapsing it into one burst. The CPU side
// also renders up to wall-clock every miaAudioCatchupTicks bus cycles
// (audioCatchUp) and leaves the frames for Read, so the sequencer, which steps
// as samples render, keeps wall-clock time however rarely the device asks.
// a.mu guards all of this - the queue, the engine, and the render loop.

const (
	miaAudioSampleRate     = 48000
	miaAudioTickRate       = 24000
	miaAudioSamplesPerTick = miaAudioSampleRate / miaAudioTickRate
	miaAudioVoiceCount     = 4
	miaAudioVoiceSize      = 16

	miaAudioStateOffset  = 0x12000
	miaAudioStateSize    = 0x60
	miaAudioHeaderOffset = miaAudioStateOffset
	miaAudioHeaderSize   = 0x10
	miaAudioVoicesOffset = miaAudioStateOffset + miaAudioHeaderSize
	miaAudioFilterOffset = miaAudioVoicesOffset + miaAudioVoiceCount*miaAudioVoiceSize
	miaAudioFilterSize   = 0x10

	// Version 3 added the filter block, MOD_SOURCE and the SYNC and RING
	// control bits, and made WAVEFORM a set of waveform bits.
	miaAudioVersion = 3

	miaAudioHeaderVersion  = 0x00
	miaAudioHeaderVolume   = 0x01
	miaAudioHeaderStatus   = 0x02
	miaAudioHeaderChannels = 0x03
	miaAudioHeaderRateL    = 0x04
	miaAudioHeaderRateH    = 0x05
	miaAudioHeaderFlags    = 0x06

	miaAudioStatusActive        uint8 = 1 << 0
	miaAudioStatusQueueOverflow uint8 = 1 << 1
	miaAudioFlagStereo          uint8 = 1 << 0

	miaAudioVoiceFreqL          = 0x00
	miaAudioVoiceFreqH          = 0x01
	miaAudioVoicePulseWidth     = 0x02
	miaAudioVoiceAttackDecay    = 0x03
	miaAudioVoiceSustainRelease = 0x04
	miaAudioVoiceWaveform       = 0x05
	miaAudioVoicePan            = 0x06
	miaAudioVoiceControl        = 0x07
	miaAudioVoiceVolume         = 0x08
	// MOD_SOURCE: the voice (bits 0-1) whose oscillator drives this voice's
	// SYNC and RING. Reset makes it the previous voice: 0 <- 3, 1 <- 0, ...
	miaAudioVoiceModSource = 0x0C

	// Master volume is a 4-bit level in the header VOLUME byte (0 silent, 15
	// full), mirroring SID $D418. Per-voice VOLUME is a linear 8-bit trim (255 =
	// unity) applied after the envelope and before panning. Both default to full.
	miaAudioMasterVolumeMax     uint8 = 0x0F
	miaAudioMasterVolumeDefault uint8 = 0x0F
	miaAudioVoiceVolumeDefault  uint8 = 0xFF

	// WAVEFORM bits, combined as the AND of their outputs. Bits 4-7 are the
	// SID's: pulse is high from PULSE_WIDTH on; noise is a 23-bit LFSR
	// clocked 16 times a cycle. 0, or any reserved bit (0-2), is silence.
	miaAudioWaveSine         uint8 = 0x08
	miaAudioWaveTriangle     uint8 = 0x10
	miaAudioWaveSaw          uint8 = 0x20
	miaAudioWavePulse        uint8 = 0x40
	miaAudioWaveNoise        uint8 = 0x80
	miaAudioWaveformReserved uint8 = 0x07

	miaAudioControlGate       uint8 = 1 << 0
	miaAudioControlResetPhase uint8 = 1 << 1
	// Hard sync (the phase restarts when MOD_SOURCE's top phase bit rises) and
	// ring modulation (a triangle inverts while MOD_SOURCE's top bit is set).
	miaAudioControlSync uint8 = 1 << 2
	miaAudioControlRing uint8 = 1 << 3

	// The filter block (offsets from miaAudioFilterOffset).
	miaAudioFilterCutoffL            = 0x00
	miaAudioFilterCutoffH            = 0x01
	miaAudioFilterResonance          = 0x02
	miaAudioFilterMode               = 0x03
	miaAudioFilterRoute              = 0x04
	miaAudioFilterModeLowPass  uint8 = 1 << 0
	miaAudioFilterModeBandPass uint8 = 1 << 1
	miaAudioFilterModeHighPass uint8 = 1 << 2
	miaAudioFilterCutoffMax          = 20000

	miaAudioIndexAll    uint8 = 0xE6
	miaAudioIndexVoice0 uint8 = 0xE7
	miaAudioIndexVoice1 uint8 = 0xE8
	miaAudioIndexVoice2 uint8 = 0xE9
	miaAudioIndexVoice3 uint8 = 0xEA
	miaAudioIndexHeader uint8 = 0xEB
	// The filter block's index, after the sequencer-status ids ($EC-$EF). The
	// ROM kernel's ids start after it.
	miaAudioIndexFilter uint8 = 0xF0
)

// Internal engine constants, mirroring audio.c.
const (
	miaAudioPWMBits   = 10
	miaAudioPWMCenter = 1 << (miaAudioPWMBits - 1)
	miaAudioEnvMax    = 256 << 16

	// Timestamped-write queue depth. Power of two. ~1024 covers many seconds of
	// dense note writes if the oto callback stalls; on overflow the oldest write
	// is applied immediately (it loses sub-ms timing precision, never the write).
	miaAudioQueueSize = 1024

	// Host output is rendered at full 16-bit resolution. The firmware clamps the
	// mix to a signed 10-bit PWM sample; we keep that exact clamp (so clipping
	// distortion matches real hardware) and then scale 10-bit -> 16-bit.
	miaAudioOutputShift = 16 - miaAudioPWMBits

	// Real-time host-output pacing. oto's mux asks miaAudioReader.Read for up to
	// a full player buffer of frames per call (its default is 500 ms) and would
	// take all of it at once; rendering that much in a single call collapses
	// every queued register write into the first few frames and drops short
	// notes. So the oto-driven reader renders no further ahead of wall-clock than
	// a small lead, and lets wall-clock - which the oto callback also advances on
	// as it consumes at the device rate - pace the rest. The debug/test reader
	// (capToWallClock false) still renders exactly what it is asked.
	miaAudioLeadSamples   = miaAudioSampleRate * 40 / 1000  // 40 ms rendered ahead of wall-clock
	miaAudioMaxLagSamples = miaAudioSampleRate * 333 / 1000 // >~300 ms behind wall-clock: snap the cursor forward

	// Bus cycles between audioCatchUp's renders up to wall-clock: about half a
	// millisecond at 1 MHz.
	miaAudioCatchupTicks = 512
)

// miaAudioVoiceOffset returns the RAM offset of a voice's 8-byte register record.
func miaAudioVoiceOffset(voice int) uint32 {
	return uint32(miaAudioVoicesOffset + voice*miaAudioVoiceSize)
}

// miaAudioRate converts an envelope time in milliseconds into the per-tick
// fixed-point step used by the ADSR engine, mirroring the AUDIO_RATE macro.
func miaAudioRate(ms uint32) uint32 {
	return uint32((uint64(miaAudioEnvMax) * 1000) / (uint64(miaAudioTickRate) * uint64(ms)))
}

type miaAudioADSR uint8

const (
	miaADSRRelease miaAudioADSR = iota
	miaADSRAttack
	miaADSRDecay
	miaADSRSustain
)

// miaAudioVoice holds the live engine state for one voice. The leading fields
// mirror the cached registers; the trailing fields are the oscillator/envelope
// runtime state.
type miaAudioVoice struct {
	freqQ4     uint16
	phaseInc   uint32
	pulseWidth uint8
	volume     uint8
	attack     uint8
	decay      uint8
	sustain    uint8
	release    uint8
	waveform   uint8
	pan        int8
	control    uint8
	panL       uint8
	panR       uint8

	modSource uint8 // MOD_SOURCE: the voice driving SYNC and RING

	adsr   miaAudioADSR
	vol    uint32
	phase  uint32
	lfsr   uint32 // the noise's 23-bit shift register
	noise8 uint8  // ... and its output byte
}

// miaAudioFilter is the filter's state, mirroring audio_filter_t: a
// state-variable filter in its topology-preserving form on the left and right
// sums of the routed voices. g, kg and d are Q16; the states are Q12 samples.
type miaAudioFilter struct {
	cutoff    uint16
	resonance uint8
	mode      uint8
	route     uint8
	g         uint32
	kg        uint32
	d         uint32
	s1L, s2L  int32
	s1R, s2R  int32
}

const (
	miaAudioFilterShift  = 12
	miaAudioFilterStepHz = 80
	// Q16 sqrt(2): the damping at RESONANCE 0 (Q 0.71); each step takes 299
	// off, down to 16437 (Q 4) at 255.
	miaAudioFilterKMax  = 92682
	miaAudioFilterKStep = 299
)

// miaAudioFilterG is tan(pi * fc / 48000) in Q16 for fc = 0, 80, ..., 20000 Hz,
// the firmware's audio_filter_g.
var miaAudioFilterG = [miaAudioFilterCutoffMax/miaAudioFilterStepHz + 1]uint32{
	0, 343, 686, 1030, 1373, 1716, 2060, 2403, 2747, 3091,
	3435, 3779, 4123, 4468, 4813, 5158, 5503, 5849, 6195, 6541,
	6888, 7235, 7583, 7931, 8279, 8628, 8977, 9327, 9678, 10028,
	10380, 10732, 11085, 11438, 11792, 12146, 12502, 12858, 13214, 13572,
	13930, 14289, 14649, 15010, 15371, 15734, 16097, 16462, 16827, 17193,
	17560, 17929, 18298, 18668, 19040, 19413, 19786, 20162, 20538, 20915,
	21294, 21674, 22055, 22438, 22822, 23208, 23594, 23983, 24373, 24764,
	25157, 25551, 25948, 26345, 26745, 27146, 27549, 27953, 28360, 28768,
	29179, 29591, 30005, 30421, 30839, 31259, 31681, 32106, 32532, 32961,
	33392, 33826, 34261, 34700, 35140, 35583, 36029, 36477, 36928, 37381,
	37837, 38296, 38758, 39222, 39690, 40161, 40634, 41111, 41590, 42073,
	42560, 43049, 43542, 44038, 44538, 45042, 45549, 46059, 46574, 47092,
	47615, 48141, 48671, 49206, 49745, 50288, 50835, 51387, 51943, 52504,
	53070, 53641, 54216, 54797, 55382, 55973, 56569, 57171, 57778, 58390,
	59009, 59633, 60263, 60900, 61542, 62191, 62847, 63509, 64178, 64853,
	65536, 66226, 66923, 67628, 68340, 69061, 69789, 70525, 71270, 72023,
	72785, 73556, 74336, 75125, 75924, 76733, 77551, 78380, 79219, 80069,
	80930, 81802, 82686, 83581, 84489, 85408, 86340, 87286, 88244, 89216,
	90203, 91203, 92218, 93248, 94294, 95355, 96433, 97528, 98640, 99769,
	100917, 102083, 103268, 104473, 105699, 106945, 108213, 109503, 110815, 112151,
	113512, 114897, 116308, 117745, 119210, 120702, 122224, 123776, 125359, 126974,
	128622, 130304, 132021, 133776, 135568, 137399, 139271, 141185, 143143, 145146,
	147196, 149295, 151445, 153647, 155904, 158218, 160591, 163026, 165525, 168091,
	170727, 173436, 176221, 179086, 182033, 185068, 188194, 191415, 194736, 198163,
	201699, 205351, 209126, 213028, 217066, 221246, 225576, 230066, 234724, 239559,
	244584,
}

type miaAudioQueueEntry struct {
	dueSample uint64 // audio-sample time this write should take effect
	loc       uint8
	value     uint8
}

// miaAudioState is the emulator's audio subsystem state, embedded in
// emulated_mia. a.mu guards everything below; it is taken by the CPU-Tick
// goroutine (audioCore1OnWrite), the terminal-console goroutine (consoleAudio),
// and the oto callback goroutine (miaAudioReader.Read).
type miaAudioState struct {
	mu sync.Mutex

	// seqActive is true while any sequencer voice runs or a sequence-done IRQ
	// is pending. It is written with mu held and lets the per-cycle service
	// skip taking mu when the sequencer is idle.
	seqActive atomic.Bool

	voices [miaAudioVoiceCount]miaAudioVoice
	filter miaAudioFilter

	// Background sequencer (TRACK/BAND/VTAKE/VGIVE). See audio_sequencer.go.
	// seqRAM is a view of c.memory from each track base to the top of MIA RAM.
	// The reader holds c.mu before a.mu while decoding, so CPU writes to a
	// running track are visible without racing the audio goroutine.
	seq            [miaAudioVoiceCount]miaAudioSeqVoice
	seqRAM         [miaAudioVoiceCount][]byte
	seqClock       uint32 // free-running tick counter, internal only - never exposed to BASIC
	seqDonePending bool   // a voice reached END with no loop; drained by audioSeqService
	subSample      int    // output samples into the current tick; 0 = the tick's own sample

	active       bool
	masterVolume uint8

	// Timestamped write queue. Each audio-block write the 6502 makes is stamped
	// with the wall-clock audio-sample it is due (time since enable * 48 kHz) and
	// applied by Read when the render passes it - so a starved-then-catching-up
	// oto callback spreads the backlog across the frames it renders instead of
	// bursting (which lost short notes). Wall-clock, not CPU cycles: the oto
	// callback advances on wall-clock too, so the two can never drift apart.
	audioEpoch      time.Time // when audio was last enabled
	renderedSamples uint64    // frames Read has produced since audioEpoch
	queue           [miaAudioQueueSize]miaAudioQueueEntry
	qHead           int
	qTail           int

	// Host output. The oto context is process-wide (oto allows only one), so it
	// is created lazily and shared; each chip owns one player. hostDisabled
	// suppresses host output entirely (used by tests so they never open a real
	// audio device); outputErr records a failed device open for diagnostics.
	player       miaAudioPlayer
	hostDisabled bool
	outputErr    error

	// Frames audioCatchUp rendered before the device asked for them, 4 bytes
	// each from aheadStart on; Read hands them out before it renders more.
	ahead      []byte
	aheadStart int
	// Bus cycles since audioCatchUp last rendered. Only Tick touches it, under c.mu.
	catchupTick int
}

// miaAudioPlayer is the host audio output: an oto player where host audio is
// available (audio_host.go), none in a Linux build without cgo
// (audio_host_nocgo.go).
type miaAudioPlayer interface {
	Play()
	Pause()
	Close() error
}

// The sine table and envelope-rate tables are deterministic and shared by all
// chips, mirroring the firmware's static tables.
var (
	miaAudioSineTable [256]uint8

	miaAudioLevelTable = [16]uint32{
		0 << 16, 17 << 16, 34 << 16, 51 << 16,
		68 << 16, 85 << 16, 102 << 16, 119 << 16,
		137 << 16, 154 << 16, 171 << 16, 188 << 16,
		205 << 16, 222 << 16, 239 << 16, 256 << 16,
	}

	miaAudioAttackTable = [16]uint32{
		miaAudioRate(2), miaAudioRate(8), miaAudioRate(16), miaAudioRate(24),
		miaAudioRate(38), miaAudioRate(56), miaAudioRate(68), miaAudioRate(80),
		miaAudioRate(100), miaAudioRate(250), miaAudioRate(500), miaAudioRate(800),
		miaAudioRate(1000), miaAudioRate(3000), miaAudioRate(5000), miaAudioRate(8000),
	}

	miaAudioDecayReleaseTable = [16]uint32{
		miaAudioRate(6), miaAudioRate(24), miaAudioRate(48), miaAudioRate(72),
		miaAudioRate(114), miaAudioRate(168), miaAudioRate(204), miaAudioRate(240),
		miaAudioRate(300), miaAudioRate(750), miaAudioRate(1500), miaAudioRate(2400),
		miaAudioRate(3000), miaAudioRate(9000), miaAudioRate(15000), miaAudioRate(24000),
	}
)

func init() {
	for i := 0; i < 256; i++ {
		miaAudioSineTable[i] = uint8(math.Round(127.5 + math.Sin((math.Pi*2.0/256.0)*float64(i))*127.5))
	}
}

/**************************************************************************************************
 * Pure engine helpers
 **************************************************************************************************/

func miaAudioPhaseInc(freqQ4 uint16) uint32 {
	if freqQ4 == 0 {
		return 0
	}

	return uint32((uint64(freqQ4) << 32) / (uint64(miaAudioSampleRate) * 16))
}

// miaAudioMasterGain maps the 4-bit master volume 0..15 to a 0..255 gain (unity
// at 15), mirroring audio_master_gain in the firmware. It scales the summed
// stereo mix before the output clamp.
func miaAudioMasterGain(v uint8) int32 {
	return int32(v&miaAudioMasterVolumeMax) * 17
}

func miaAudioUpdatePan(voice *miaAudioVoice, pan int8) {
	if pan < -64 {
		pan = -64
	}
	if pan > 63 {
		pan = 63
	}

	voice.pan = pan
	voice.panL = uint8(64 - int(pan))
	voice.panR = uint8(64 + int(pan))
}

// clockLFSR steps the noise's shift register (bit 22 XOR bit 17 in at
// the bottom) and sets its output byte from bits 20, 18, 14, 11, 9, 5, 2 and 0,
// mirroring audio_clock_lfsr.
func (v *miaAudioVoice) clockLFSR() {
	r := v.lfsr
	r = ((r << 1) | (((r >> 22) ^ (r >> 17)) & 1)) & 0x7FFFFF
	v.lfsr = r
	v.noise8 = uint8(((r >> 13) & 0x80) | ((r >> 12) & 0x40) | ((r >> 9) & 0x20) |
		((r >> 7) & 0x10) | ((r >> 6) & 0x08) | ((r >> 3) & 0x04) |
		((r >> 1) & 0x02) | (r & 0x01))
}

// nextSample returns the voice's raw sample at its current phase, mirroring
// audio_next_sample: each selected waveform as an unsigned byte, ANDed, then
// centred. sourcePhase is its MOD_SOURCE's, for RING.
func (v *miaAudioVoice) nextSample(sourcePhase uint32) int8 {
	phase := uint8(v.phase >> 24)
	waveform := v.waveform

	if waveform == 0 || waveform&miaAudioWaveformReserved != 0 {
		return 0
	}
	out := uint8(0xFF)
	if waveform&miaAudioWaveSine != 0 {
		out &= miaAudioSineTable[phase]
	}
	if waveform&miaAudioWaveTriangle != 0 {
		msb := phase
		if v.control&miaAudioControlRing != 0 {
			msb ^= uint8(sourcePhase >> 24)
		}
		if msb&0x80 != 0 {
			out &= ^phase << 1
		} else {
			out &= phase << 1
		}
	}
	if waveform&miaAudioWaveSaw != 0 {
		out &= phase
	}
	if waveform&miaAudioWavePulse != 0 && phase < v.pulseWidth {
		out = 0
	}
	if waveform&miaAudioWaveNoise != 0 {
		out &= v.noise8
	}
	return int8(int16(out) - 128)
}

// update recomputes the filter's coefficients from its cutoff and resonance,
// mirroring audio_filter_update.
func (f *miaAudioFilter) update() {
	cutoff := uint32(f.cutoff)
	if cutoff > miaAudioFilterCutoffMax {
		cutoff = miaAudioFilterCutoffMax
	}
	i := cutoff / miaAudioFilterStepHz
	frac := cutoff % miaAudioFilterStepHz
	g := miaAudioFilterG[i]
	if frac != 0 {
		g += (miaAudioFilterG[i+1] - g) * frac / miaAudioFilterStepHz
	}
	k := uint32(miaAudioFilterKMax) - uint32(miaAudioFilterKStep)*uint32(f.resonance)
	den := uint32(65536) + uint32((uint64(k)*uint64(g))>>16) + uint32((uint64(g)*uint64(g))>>16)

	f.g = g
	f.kg = k + g
	f.d = 0xFFFFFFFF / den
}

// run filters one sample of one channel: in is the routed voices' sum; the
// result is the selected outputs' sum. It mirrors audio_filter_run.
func (f *miaAudioFilter) run(s1, s2 *int32, in int32) int32 {
	x := in * (1 << miaAudioFilterShift)
	feedback := x - int32((int64(f.kg)*int64(*s1))>>16) - *s2
	hp := int32((int64(feedback) * int64(f.d)) >> 16)
	v1 := int32((int64(f.g) * int64(hp)) >> 16)
	bp := v1 + *s1
	*s1 = bp + v1
	v2 := int32((int64(f.g) * int64(bp)) >> 16)
	lp := v2 + *s2
	*s2 = lp + v2

	var out int32
	if f.mode&miaAudioFilterModeLowPass != 0 {
		out += lp
	}
	if f.mode&miaAudioFilterModeBandPass != 0 {
		out += bp
	}
	if f.mode&miaAudioFilterModeHighPass != 0 {
		out += hp
	}
	return out >> miaAudioFilterShift
}

// updateEnvelope advances the ADSR envelope one tick.
func (v *miaAudioVoice) updateEnvelope() {
	sustainTarget := miaAudioLevelTable[v.sustain]

	switch v.adsr {
	case miaADSRAttack:
		v.vol += miaAudioAttackTable[v.attack]
		if v.vol >= miaAudioEnvMax {
			v.vol = miaAudioEnvMax
			v.adsr = miaADSRDecay
		}
	case miaADSRDecay:
		if v.vol <= sustainTarget {
			v.vol = sustainTarget
			v.adsr = miaADSRSustain
		} else {
			rate := miaAudioDecayReleaseTable[v.decay]
			if v.vol <= sustainTarget+rate {
				v.vol = sustainTarget
				v.adsr = miaADSRSustain
			} else {
				v.vol -= rate
			}
		}
	case miaADSRSustain:
		v.vol = sustainTarget
	case miaADSRRelease:
		fallthrough
	default:
		rate := miaAudioDecayReleaseTable[v.release]
		if v.vol <= rate {
			v.vol = 0
		} else {
			v.vol -= rate
		}
	}
}

// resetVoiceState clears a voice's runtime engine state, mirroring
// audio_reset_voice_state.
func (a *miaAudioState) resetVoiceState(voice int) {
	state := &a.voices[voice]
	*state = miaAudioVoice{}
	state.pulseWidth = 128
	state.volume = miaAudioVoiceVolumeDefault
	state.adsr = miaADSRRelease
	state.lfsr = 0x7FFFFF
	state.modSource = uint8((voice + miaAudioVoiceCount - 1) % miaAudioVoiceCount)
	miaAudioUpdatePan(state, 0)
}

// applyRegister applies one queued register byte to the engine. It mirrors
// audio_apply_register but never reads MIA RAM: the 16-bit frequency is patched
// from the cached value so the render goroutine stays RAM-free.
func (a *miaAudioState) applyRegister(loc, value uint8) {
	if loc == miaAudioHeaderVolume {
		a.masterVolume = value
		return
	}

	if loc >= miaAudioFilterOffset-miaAudioStateOffset {
		f := &a.filter
		switch loc - (miaAudioFilterOffset - miaAudioStateOffset) {
		case miaAudioFilterCutoffL:
			f.cutoff = (f.cutoff & 0xFF00) | uint16(value)
			f.update()
		case miaAudioFilterCutoffH:
			f.cutoff = (f.cutoff & 0x00FF) | uint16(value)<<8
			f.update()
		case miaAudioFilterResonance:
			f.resonance = value
			f.update()
		case miaAudioFilterMode:
			f.mode = value
		case miaAudioFilterRoute:
			f.route = value
		}
		return
	}

	if loc < miaAudioHeaderSize || loc >= miaAudioHeaderSize+miaAudioVoiceCount*miaAudioVoiceSize {
		return
	}

	rel := loc - miaAudioHeaderSize
	voice := rel / miaAudioVoiceSize
	field := rel % miaAudioVoiceSize
	if int(voice) >= miaAudioVoiceCount {
		return
	}

	state := &a.voices[voice]

	switch field {
	case miaAudioVoiceFreqL:
		state.freqQ4 = (state.freqQ4 & 0xFF00) | uint16(value)
		state.phaseInc = miaAudioPhaseInc(state.freqQ4)
	case miaAudioVoiceFreqH:
		state.freqQ4 = (state.freqQ4 & 0x00FF) | uint16(value)<<8
		state.phaseInc = miaAudioPhaseInc(state.freqQ4)
	case miaAudioVoicePulseWidth:
		state.pulseWidth = value
	case miaAudioVoiceVolume:
		state.volume = value
	case miaAudioVoiceAttackDecay:
		state.attack = value >> 4
		state.decay = value & 0x0F
	case miaAudioVoiceSustainRelease:
		state.sustain = value >> 4
		state.release = value & 0x0F
	case miaAudioVoiceWaveform:
		state.waveform = value
	case miaAudioVoiceModSource:
		state.modSource = value & (miaAudioVoiceCount - 1)
	case miaAudioVoicePan:
		miaAudioUpdatePan(state, int8(value))
	case miaAudioVoiceControl:
		oldGate := state.control&miaAudioControlGate != 0
		newGate := value&miaAudioControlGate != 0
		if value&miaAudioControlResetPhase != 0 {
			state.phase = 0
			state.lfsr = 0x7FFFFF
		}
		if !oldGate && newGate {
			state.adsr = miaADSRAttack
			state.vol = 0
		} else if oldGate && !newGate {
			state.adsr = miaADSRRelease
		}
		state.control = value
	}
}

// wallSampleLocked is the wall-clock audio-sample count since audio was enabled.
// Caller holds a.mu.
func (a *miaAudioState) wallSampleLocked() uint64 {
	if a.audioEpoch.IsZero() {
		return 0
	}
	return uint64(time.Since(a.audioEpoch).Seconds() * float64(miaAudioSampleRate))
}

// renderFrameLocked advances the render cursor one frame, applying the writes
// due by then, and mixes it (silence while the engine is stopped). Read and
// audioCatchUp both render through it, so they share one timeline. Caller
// holds a.mu.
func (a *miaAudioState) renderFrameLocked() (int16, int16) {
	a.renderedSamples++
	a.audioApplyDueLocked(a.renderedSamples)
	if !a.active {
		return 0, 0
	}
	return a.renderSampleLocked()
}

// dropAheadLocked forgets the frames rendered ahead of the device. Caller
// holds a.mu.
func (a *miaAudioState) dropAheadLocked() {
	a.ahead = a.ahead[:0]
	a.aheadStart = 0
}

// audioApplyDueLocked applies every queued write whose due sample has been
// reached. Caller holds a.mu.
func (a *miaAudioState) audioApplyDueLocked(upto uint64) {
	for a.qTail != a.qHead && a.queue[a.qTail].dueSample <= upto {
		e := a.queue[a.qTail]
		a.qTail = (a.qTail + 1) & (miaAudioQueueSize - 1)
		a.applyRegister(e.loc, e.value)
	}
}

// renderSampleLocked mixes one stereo sample. Caller holds a.mu. It mirrors
// audio_irq_handler: the first sample of each tick first steps the sequencer
// and the envelopes, then every sample runs the oscillators and the mix,
// keeping the firmware's 10-bit clamp and scaling the result up to the host's
// 16-bit range.
func (a *miaAudioState) renderSampleLocked() (int16, int16) {
	if a.subSample == 0 {
		for v := 0; v < miaAudioVoiceCount; v++ {
			a.seqStep(v)
		}
		a.seqClock++
		for v := 0; v < miaAudioVoiceCount; v++ {
			a.voices[v].updateEnvelope()
		}
	}
	a.subSample = (a.subSample + 1) % miaAudioSamplesPerTick

	// The oscillators step together, so SYNC and RING see their source's same
	// sample: every phase moves on (and the noise clocks 16 times a cycle),
	// then hard sync restarts phases, then the waveforms are read.
	var msbRising uint32

	for i := 0; i < miaAudioVoiceCount; i++ {
		voice := &a.voices[i]
		old := voice.phase
		now := old + voice.phaseInc

		voice.phase = now
		msbRising |= ((now &^ old) >> 31) << i
		if voice.waveform&miaAudioWaveNoise != 0 && (now^old)>>28 != 0 {
			voice.clockLFSR()
		}
	}
	for i := 0; i < miaAudioVoiceCount; i++ {
		voice := &a.voices[i]
		if voice.control&miaAudioControlSync != 0 && msbRising&(1<<voice.modSource) != 0 {
			voice.phase = 0
		}
	}

	var sampleL, sampleR, filterL, filterR int32
	route := a.filter.route

	for i := 0; i < miaAudioVoiceCount; i++ {
		voice := &a.voices[i]

		sample := int32(voice.nextSample(a.voices[voice.modSource].phase))
		sample = (sample * int32(voice.vol>>16)) >> 8
		sample = (sample * int32(voice.volume)) >> 8

		left := (sample * int32(voice.panL)) >> 7
		right := (sample * int32(voice.panR)) >> 7
		if route&(1<<i) != 0 {
			filterL += left
			filterR += right
		} else {
			sampleL += left
			sampleR += right
		}
	}

	f := &a.filter
	if route != 0 {
		sampleL += f.run(&f.s1L, &f.s2L, filterL)
		sampleR += f.run(&f.s1R, &f.s2R, filterR)
	} else {
		f.s1L, f.s2L, f.s1R, f.s2R = 0, 0, 0, 0
	}

	masterGain := miaAudioMasterGain(a.masterVolume)
	sampleL = (sampleL * masterGain) >> 8
	sampleR = (sampleR * masterGain) >> 8

	const maxVal = int32(1<<(miaAudioPWMBits-1)) - 1
	const minVal = int32(-(1 << (miaAudioPWMBits - 1)))

	sampleL = miaAudioClamp(sampleL, minVal, maxVal)
	sampleR = miaAudioClamp(sampleR, minVal, maxVal)

	return int16(sampleL << miaAudioOutputShift), int16(sampleR << miaAudioOutputShift)
}

func miaAudioClamp(value, lo, hi int32) int32 {
	if value < lo {
		return lo
	}
	if value > hi {
		return hi
	}
	return value
}

/**************************************************************************************************
 * RAM-backed engine sync (run under c.mu)
 **************************************************************************************************/

func (c *emulated_mia) audioReadU16(offset uint32) uint16 {
	return uint16(c.memory[offset]) | uint16(c.memory[offset+1])<<8
}

func (c *emulated_mia) audioWriteU16(offset uint32, value uint16) {
	c.memory[offset] = uint8(value)
	c.memory[offset+1] = uint8(value >> 8)
}

// audioSyncVoiceRegisters loads one voice's engine state from its RAM record,
// mirroring audio_sync_voice_registers. Caller holds c.mu and c.audio.mu.
func (c *emulated_mia) audioSyncVoiceRegisters(voice int) {
	state := &c.audio.voices[voice]
	base := miaAudioVoiceOffset(voice)

	freqQ4 := c.audioReadU16(base + miaAudioVoiceFreqL)
	attackDecay := c.memory[base+miaAudioVoiceAttackDecay]
	sustainRelease := c.memory[base+miaAudioVoiceSustainRelease]
	control := c.memory[base+miaAudioVoiceControl]
	oldGate := state.control&miaAudioControlGate != 0
	newGate := control&miaAudioControlGate != 0

	state.freqQ4 = freqQ4
	state.phaseInc = miaAudioPhaseInc(freqQ4)
	state.pulseWidth = c.memory[base+miaAudioVoicePulseWidth]
	state.volume = c.memory[base+miaAudioVoiceVolume]
	state.attack = attackDecay >> 4
	state.decay = attackDecay & 0x0F
	state.sustain = sustainRelease >> 4
	state.release = sustainRelease & 0x0F
	state.waveform = c.memory[base+miaAudioVoiceWaveform]
	state.modSource = c.memory[base+miaAudioVoiceModSource] & (miaAudioVoiceCount - 1)
	miaAudioUpdatePan(state, int8(c.memory[base+miaAudioVoicePan]))

	if control&miaAudioControlResetPhase != 0 {
		state.phase = 0
		state.lfsr = 0x7FFFFF
	}
	if !oldGate && newGate {
		state.adsr = miaADSRAttack
		state.vol = 0
	} else if oldGate && !newGate {
		state.adsr = miaADSRRelease
	}
	state.control = control
}

// audioSyncFromMemory reloads the master volume, every voice and the filter
// from RAM. Caller holds c.mu and c.audio.mu.
func (c *emulated_mia) audioSyncFromMemory() {
	c.audio.masterVolume = c.memory[miaAudioHeaderOffset+miaAudioHeaderVolume]
	for voice := 0; voice < miaAudioVoiceCount; voice++ {
		c.audioSyncVoiceRegisters(voice)
	}
	f := &c.audio.filter
	f.cutoff = c.audioReadU16(miaAudioFilterOffset + miaAudioFilterCutoffL)
	f.resonance = c.memory[miaAudioFilterOffset+miaAudioFilterResonance]
	f.mode = c.memory[miaAudioFilterOffset+miaAudioFilterMode]
	f.route = c.memory[miaAudioFilterOffset+miaAudioFilterRoute]
	f.update()
}

/**************************************************************************************************
 * Lifecycle and command entry points (run under c.mu)
 **************************************************************************************************/

// audioInit builds the audio RAM defaults and indexes. It is part of the chip
// reset path. mia_audio_init's one-time work (sine/rate tables, PWM hardware
// setup) has no per-instance analog here: the tables are package globals and the
// host device is opened lazily on first enable.
func (c *emulated_mia) audioResetRuntimeState() {
	c.audioStop()

	a := &c.audio
	a.mu.Lock()
	for i := uint32(0); i < miaAudioStateSize; i++ {
		c.memory[miaAudioStateOffset+i] = 0
	}
	c.memory[miaAudioHeaderOffset+miaAudioHeaderVersion] = miaAudioVersion
	c.memory[miaAudioHeaderOffset+miaAudioHeaderVolume] = miaAudioMasterVolumeDefault
	c.memory[miaAudioHeaderOffset+miaAudioHeaderChannels] = miaAudioVoiceCount
	c.audioWriteU16(miaAudioHeaderOffset+miaAudioHeaderRateL, miaAudioTickRate) // the unit of NOTE/TIE/REST durations
	c.memory[miaAudioHeaderOffset+miaAudioHeaderFlags] = miaAudioFlagStereo
	a.masterVolume = miaAudioMasterVolumeDefault

	for voice := 0; voice < miaAudioVoiceCount; voice++ {
		base := miaAudioVoiceOffset(voice)
		c.memory[base+miaAudioVoicePulseWidth] = 128
		c.memory[base+miaAudioVoiceSustainRelease] = 0xF5
		c.memory[base+miaAudioVoiceWaveform] = miaAudioWavePulse
		c.memory[base+miaAudioVoicePan] = 0
		c.memory[base+miaAudioVoiceVolume] = miaAudioVoiceVolumeDefault
		a.resetVoiceState(voice)
		c.memory[base+miaAudioVoiceModSource] = a.voices[voice].modSource
	}
	a.filter = miaAudioFilter{}
	a.filter.update()

	a.qHead = 0
	a.qTail = 0
	a.dropAheadLocked()
	a.mu.Unlock()

	c.audioConfigureIndexes()
	c.audioSeqResetRuntimeState()
}

// audioEnable synchronizes the engine from RAM and starts host output, mirroring
// mia_audio_enable. Host output is started asynchronously so a slow device open
// never stalls the 6502 command path.
func (c *emulated_mia) audioEnable() {
	a := &c.audio
	a.mu.Lock()
	a.qHead = 0
	a.qTail = 0
	a.audioEpoch = time.Now()
	a.renderedSamples = 0
	a.dropAheadLocked()
	a.subSample = 0
	c.audioSyncFromMemory()
	a.active = true
	a.mu.Unlock()

	status := c.memory[miaAudioHeaderOffset+miaAudioHeaderStatus]
	status = (status &^ miaAudioStatusQueueOverflow) | miaAudioStatusActive
	c.memory[miaAudioHeaderOffset+miaAudioHeaderStatus] = status
	c.statusSet(miaStatusAudioActive)

	go c.audioStartOutput()
}

// audioStop halts the engine and pauses host output, mirroring mia_audio_stop.
func (c *emulated_mia) audioStop() {
	a := &c.audio
	a.mu.Lock()
	wasActive := a.active
	a.active = false
	player := a.player
	a.mu.Unlock()

	if player != nil && wasActive {
		player.Pause()
	}

	c.memory[miaAudioHeaderOffset+miaAudioHeaderStatus] &^= miaAudioStatusActive
	c.statusClear(miaStatusAudioActive)
}

// audioReset stops audio and clears the audio block, mirroring mia_audio_reset.
func (c *emulated_mia) audioReset() {
	c.audioStop()
	c.audioResetRuntimeState()
}

// audioReclock mirrors mia_audio_reclock. On real hardware a PHI2 speed change
// alters clk_sys, so the PWM sample-timer wrap is recomputed to hold 48 kHz
// (and below ~72 Hz PHI2 the firmware pauses audio, which the emulator does not
// model: its render clock is the host's, not clk_sys). The
// emulator stamps writes with wall-clock time and renders at the real device
// rate, so a PHI2 speed change needs no mapping fix-up here - just flush any
// pending writes (whose spacing predates the speed change) and re-base the
// wall-clock epoch so accumulated render lag does not carry across.
func (c *emulated_mia) audioReclock() {
	a := &c.audio
	a.mu.Lock()
	a.audioApplyDueLocked(^uint64(0)) // flush pending writes (their old timing is moot)
	a.audioEpoch = time.Now()
	a.renderedSamples = 0
	a.dropAheadLocked()
	a.mu.Unlock()
}

// audioIsActive reports whether the audio engine is running.
func (c *emulated_mia) audioIsActive() bool {
	c.audio.mu.Lock()
	defer c.audio.mu.Unlock()

	return c.audio.active
}

// DebugAudioSnapshot copies the CPU-visible audio register block. The
// sequencer's note index and status are served live by $EC-$EF instead of
// residing in c.memory, so fill those fields from the engine under its lock.
// Debug/automation only; no audio samples are rendered by this read.
func (c *emulated_mia) DebugAudioSnapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := &c.audio
	a.mu.Lock()
	defer a.mu.Unlock()

	data := append([]byte(nil), c.memory[miaAudioStateOffset:miaAudioStateOffset+miaAudioStateSize]...)
	for voice := 0; voice < miaAudioVoiceCount; voice++ {
		base := miaAudioHeaderSize + voice*miaAudioVoiceSize
		seq := a.seq[voice]
		data[base+miaAudioVoiceSeqNoteIndexL] = byte(seq.noteIndex)
		data[base+miaAudioVoiceSeqNoteIndexH] = byte(seq.noteIndex >> 8)
		var status uint8
		if seq.running {
			status |= miaAudioSeqStatusRunning
		}
		if seq.taken {
			status |= miaAudioSeqStatusTaken
		}
		data[base+miaAudioVoiceSeqStatus] = status
	}
	return data
}

// audioCore1OnWrite queues a live register write, stamped with the wall-clock
// audio-sample time it is due (time since audio was enabled). Caller holds c.mu.
// Read applies each entry at exactly its due sample, so a starved oto callback
// that catches up on a backlog spreads those writes across the samples it
// renders rather than collapsing them into one burst (which lost short notes).
func (c *emulated_mia) audioCore1OnWrite(offset uint32, value uint8) {
	if offset < miaAudioStateOffset || offset >= miaAudioStateOffset+miaAudioStateSize {
		return
	}

	a := &c.audio
	a.mu.Lock()
	if a.active {
		next := (a.qHead + 1) & (miaAudioQueueSize - 1)
		if next == a.qTail {
			// Queue full (oto callback stalled a long time): apply the oldest
			// now so nothing is lost, then make room.
			e := a.queue[a.qTail]
			a.qTail = (a.qTail + 1) & (miaAudioQueueSize - 1)
			a.applyRegister(e.loc, e.value)
		}
		a.queue[a.qHead] = miaAudioQueueEntry{
			dueSample: a.wallSampleLocked(),
			loc:       uint8(offset - miaAudioStateOffset),
			value:     value,
		}
		a.qHead = next
	}
	a.mu.Unlock()
}

// audioRAMChanged mirrors mia_audio_ram_changed: bytes of the audio block that
// a block copy or a file load changed reach the running sound as if the 6502
// had written each one. Caller holds c.mu.
func (c *emulated_mia) audioRAMChanged(offset, length uint32) {
	lo := max(offset, miaAudioStateOffset)
	hi := min(offset+length, miaAudioStateOffset+miaAudioStateSize)
	for addr := lo; addr < hi; addr++ {
		c.audioCore1OnWrite(addr, c.memory[addr])
	}
}

// audioConfigureIndexes installs the fixed $E6-$EB and $BF audio indexes,
// mirroring audio_configure_indexes.
func (c *emulated_mia) audioConfigureIndexes() {
	c.audioConfigureIndex(miaAudioIndexAll, miaAudioStateOffset, miaAudioStateSize)
	c.audioConfigureIndex(miaAudioIndexVoice0, miaAudioVoiceOffset(0), miaAudioVoiceSize)
	c.audioConfigureIndex(miaAudioIndexVoice1, miaAudioVoiceOffset(1), miaAudioVoiceSize)
	c.audioConfigureIndex(miaAudioIndexVoice2, miaAudioVoiceOffset(2), miaAudioVoiceSize)
	c.audioConfigureIndex(miaAudioIndexVoice3, miaAudioVoiceOffset(3), miaAudioVoiceSize)
	c.audioConfigureIndex(miaAudioIndexHeader, miaAudioHeaderOffset, miaAudioHeaderSize)
	c.audioConfigureIndex(miaAudioIndexFilter, miaAudioFilterOffset, miaAudioFilterSize)
}

func (c *emulated_mia) audioConfigureIndex(indexID uint8, start, length uint32) {
	c.indexes[indexID] = miaIndex{
		currentAddr: start,
		defaultAddr: start,
		limitAddr:   start + length,
		step:        1,
		flags: (1 << miaIndexFlagReadStep) |
			(1 << miaIndexFlagWriteStep) |
			(1 << miaIndexFlagWrap),
	}
}

/**************************************************************************************************
 * Host output (oto)
 **************************************************************************************************/

// miaAudioReader feeds rendered PCM to an oto player. Read runs on oto's
// callback goroutine and takes c.mu before a.mu to share live MIA RAM safely.
//
// capToWallClock is set only on the reader wired to the real oto player: it
// makes Read refuse to render further ahead than wall-clock (plus a small lead),
// so queued register writes are applied at their true wall-clock moment with
// rendered frames in between. The debug/test reader leaves it false and renders
// exactly the number of frames requested.
type miaAudioReader struct {
	chip           *emulated_mia
	capToWallClock bool
}

// Read renders PCM on demand, always continuous (no gaps, no repeats), applying
// each queued register write at its due sample as the render advances past it.
// The reader takes c.mu before a.mu for the buffer, serializing sequencer
// decoding with CPU writes in the same lock order as other MIA operations.
//
// The debug/test reader renders exactly len(buf)/4 frames. The oto-driven reader
// (capToWallClock) renders at most up to wall-clock + a small lead, returning a
// short read (possibly 0) otherwise, so that a caller willing to take half a
// second at once still only gets audio as fast as wall-clock produces it - which
// is what keeps queued note writes from collapsing into one render burst.
func (r *miaAudioReader) Read(buf []byte) (int, error) {
	a := &r.chip.audio

	frames := len(buf) / 4
	if frames == 0 {
		return 0, nil
	}

	r.chip.mu.Lock()
	defer r.chip.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()

	// Frames audioCatchUp already rendered come first.
	done := copy(buf[:frames*4], a.ahead[a.aheadStart:]) / 4
	a.aheadStart += done * 4
	if a.aheadStart == len(a.ahead) {
		a.dropAheadLocked()
	}
	rest := frames - done

	if r.capToWallClock {
		target := a.wallSampleLocked() + uint64(miaAudioLeadSamples)

		// Long stall (emulator paused, or the mux goroutine starved by the
		// busy-spin timing loop): don't let render latency grow without bound -
		// snap the cursor up to wall-clock, applying every write due before the
		// snap so nothing is lost.
		if target > a.renderedSamples+uint64(miaAudioMaxLagSamples) {
			snap := target - uint64(miaAudioLeadSamples)
			a.audioApplyDueLocked(snap)
			a.renderedSamples = snap
		}

		if a.renderedSamples >= target {
			rest = 0
		} else if avail := target - a.renderedSamples; avail < uint64(rest) {
			rest = int(avail)
		}
	}

	for f := done; f < done+rest; f++ {
		left, right := a.renderFrameLocked()
		off := f * 4
		buf[off+0] = byte(uint16(left))
		buf[off+1] = byte(uint16(left) >> 8)
		buf[off+2] = byte(uint16(right))
		buf[off+3] = byte(uint16(right) >> 8)
	}

	return (done + rest) * 4, nil
}

// audioCatchUp renders the engine up to wall-clock from the CPU side, every
// miaAudioCatchupTicks bus cycles. The sequencer - CUE, PLAYING, a track's
// register writes and its end - then keeps wall-clock time however rarely the
// host device asks for samples, and with no device at all; before, it moved
// only when the device's buffer ran low, so CUE could read 0 for a few hundred
// milliseconds after BAND. The frames wait in a.ahead for Read, so the output
// stays one continuous timeline; without a player nothing would play them,
// and they are dropped. A long stall (the emulator paused) skips to
// wall-clock, as Read does. Tests that drive the engine themselves
// (hostDisabled, or DebugSetAudioActive without an epoch) are left alone.
// Caller holds c.mu.
func (c *emulated_mia) audioCatchUp() {
	a := &c.audio
	if a.catchupTick++; a.catchupTick < miaAudioCatchupTicks {
		return
	}
	a.catchupTick = 0

	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || a.hostDisabled || a.audioEpoch.IsZero() {
		return
	}
	target := a.wallSampleLocked()
	if target <= a.renderedSamples {
		return
	}
	if target > a.renderedSamples+uint64(miaAudioMaxLagSamples) {
		a.audioApplyDueLocked(target)
		a.renderedSamples = target
		a.dropAheadLocked()
		return
	}
	keep := a.player != nil
	for a.renderedSamples < target {
		left, right := a.renderFrameLocked()
		if keep {
			a.ahead = append(a.ahead, byte(uint16(left)), byte(uint16(left)>>8), byte(uint16(right)), byte(uint16(right)>>8))
		}
	}
	// A device that stopped pulling would let the frames pile up: keep the
	// newest, as many as the stall Read tolerates before it snaps.
	if excess := len(a.ahead) - a.aheadStart - miaAudioMaxLagSamples*4; excess > 0 {
		a.aheadStart += excess
	}
	if a.aheadStart > len(a.ahead)/2 {
		a.ahead = append(a.ahead[:0], a.ahead[a.aheadStart:]...)
		a.aheadStart = 0
	}
}

// audioStartOutput lazily opens the shared oto context, creates this chip's
// player, and plays it. It runs off the c.mu path. If no host device is
// available it records the error and degrades silently, leaving the emulated
// engine running so diagnostics still work.
func (c *emulated_mia) audioStartOutput() {
	a := &c.audio

	a.mu.Lock()
	if a.hostDisabled {
		a.mu.Unlock()
		return
	}
	player := a.player
	a.mu.Unlock()

	if player == nil {
		newPlayer, err := miaAudioNewPlayer(&miaAudioReader{chip: c, capToWallClock: true})
		if err != nil {
			a.mu.Lock()
			a.outputErr = err
			a.mu.Unlock()
			return
		}

		a.mu.Lock()
		if a.player == nil {
			a.player = newPlayer
		}
		player = a.player
		a.mu.Unlock()
	}

	a.mu.Lock()
	active := a.active
	a.mu.Unlock()

	if active {
		player.Play()
	} else {
		player.Pause()
	}
}

// audioClose tears down host output. It is called from the chip Close path.
func (c *emulated_mia) audioClose() {
	a := &c.audio
	a.mu.Lock()
	player := a.player
	a.player = nil
	a.active = false
	a.mu.Unlock()

	if player != nil {
		player.Close()
	}
}

/**************************************************************************************************
 * Console diagnostics
 **************************************************************************************************/

// consoleAudio controls and reports the audio subsystem, mirroring cmd_audio.
func (c *emulated_mia) consoleAudio(args string) string {
	cmd, rest := splitConsoleCommand(strings.TrimSpace(args))

	switch cmd {
	case "", "status":
		return c.consoleAudioDetail() + "Usage: audio [status|enable|stop|reset|seq]\n"
	case "enable":
		c.mu.Lock()
		c.audioEnable()
		c.mu.Unlock()
		return "Audio: enabled\n"
	case "stop":
		c.mu.Lock()
		c.audioStop()
		c.mu.Unlock()
		return "Audio: stopped\n"
	case "reset":
		c.mu.Lock()
		c.audioReset()
		c.mu.Unlock()
		return "Audio: reset\n"
	case "seq":
		return c.consoleAudioSeq(rest)
	default:
		return "Usage: audio [status|enable|stop|reset|seq]\n"
	}
}

// consoleAudioSummary renders the one-line audio summary for the status dashboard,
// mirroring mia_audio_print_summary (adapted: host output instead of GPIO pins).
func (c *emulated_mia) consoleAudioSummary() string {
	c.audio.mu.Lock()
	active := c.audio.active
	c.audio.mu.Unlock()

	state := "stopped"
	if active {
		state = "active"
	}

	return fmt.Sprintf("Audio: %s  %d Hz  %d voices  stereo (host output)\n",
		state, miaAudioSampleRate, miaAudioVoiceCount)
}

type miaAudioVoiceDump struct {
	freqQ4         uint16
	waveform       uint8
	pulseWidth     uint8
	volume         uint8
	pan            int8
	attackDecay    uint8
	sustainRelease uint8
	control        uint8
	modSource      uint8
}

// consoleAudioDetail renders the audio subsystem detail, mirroring
// mia_audio_print_status. The firmware pin line is replaced by a host-output line.
func (c *emulated_mia) consoleAudioDetail() string {
	c.mu.Lock()
	c.audio.mu.Lock()
	active := c.audio.active
	masterVolume := c.audio.masterVolume
	hostDisabled := c.audio.hostDisabled
	hasPlayer := c.audio.player != nil
	outputErr := c.audio.outputErr
	pending := (c.audio.qHead - c.audio.qTail) & (miaAudioQueueSize - 1)
	c.audio.mu.Unlock()

	var dump [miaAudioVoiceCount]miaAudioVoiceDump
	for v := 0; v < miaAudioVoiceCount; v++ {
		base := miaAudioVoiceOffset(v)
		dump[v] = miaAudioVoiceDump{
			freqQ4:         c.audioReadU16(base + miaAudioVoiceFreqL),
			waveform:       c.memory[base+miaAudioVoiceWaveform],
			pulseWidth:     c.memory[base+miaAudioVoicePulseWidth],
			volume:         c.memory[base+miaAudioVoiceVolume],
			pan:            int8(c.memory[base+miaAudioVoicePan]),
			attackDecay:    c.memory[base+miaAudioVoiceAttackDecay],
			sustainRelease: c.memory[base+miaAudioVoiceSustainRelease],
			control:        c.memory[base+miaAudioVoiceControl],
			modSource:      c.memory[base+miaAudioVoiceModSource] & (miaAudioVoiceCount - 1),
		}
	}
	cutoff := c.audioReadU16(miaAudioFilterOffset + miaAudioFilterCutoffL)
	resonance := c.memory[miaAudioFilterOffset+miaAudioFilterResonance]
	mode := c.memory[miaAudioFilterOffset+miaAudioFilterMode]
	route := c.memory[miaAudioFilterOffset+miaAudioFilterRoute]
	c.mu.Unlock()

	var out strings.Builder
	out.WriteString("Audio:\n")
	fmt.Fprintf(&out, "  state:     %s\n", activeOrStopped(active))
	fmt.Fprintf(&out, "  rate:      %d Hz output, %d Hz sequencer/envelope tick\n", miaAudioSampleRate, miaAudioTickRate)
	fmt.Fprintf(&out, "  voices:    %d\n", miaAudioVoiceCount)
	fmt.Fprintf(&out, "  volume:    %d/15 (master)\n", masterVolume&miaAudioMasterVolumeMax)
	fmt.Fprintf(&out, "  output:    %s\n", audioOutputState(hostDisabled, hasPlayer, outputErr))
	fmt.Fprintf(&out, "  block:     $%05X-$%05X\n",
		miaAudioStateOffset, miaAudioStateOffset+miaAudioStateSize-1)
	fmt.Fprintf(&out, "  indexes:   all:$%02X  ch0:$%02X ch1:$%02X ch2:$%02X ch3:$%02X  header:$%02X  filter:$%02X\n",
		miaAudioIndexAll, miaAudioIndexVoice0, miaAudioIndexVoice1,
		miaAudioIndexVoice2, miaAudioIndexVoice3, miaAudioIndexHeader, miaAudioIndexFilter)
	modes := ""
	for _, m := range []struct {
		bit  uint8
		name string
	}{{miaAudioFilterModeLowPass, "LP "}, {miaAudioFilterModeBandPass, "BP "}, {miaAudioFilterModeHighPass, "HP"}} {
		if mode&m.bit != 0 {
			modes += m.name
		}
	}
	fmt.Fprintf(&out, "  filter:    cutoff:%d Hz  resonance:%d  mode:%s  route:$%X\n", cutoff, resonance, modes, route)
	fmt.Fprintf(&out, "  pending:   %d writes\n", pending)

	for v := 0; v < miaAudioVoiceCount; v++ {
		d := dump[v]
		gate := "off"
		if d.control&miaAudioControlGate != 0 {
			gate = "on"
		}
		if d.control&miaAudioControlSync != 0 {
			gate += " sync"
		}
		if d.control&miaAudioControlRing != 0 {
			gate += " ring"
		}
		fmt.Fprintf(&out,
			"  ch%d:      freq:%d.%d Hz  wave:$%02X  pulse:%d  vol:%d  pan:%d  AD:%X/%X  SR:%X/%X  gate:%s  mod:%d\n",
			v,
			d.freqQ4>>4,
			(d.freqQ4&0x0F)*10/16,
			d.waveform,
			d.pulseWidth,
			d.volume,
			d.pan,
			d.attackDecay>>4, d.attackDecay&0x0F,
			d.sustainRelease>>4, d.sustainRelease&0x0F,
			gate,
			d.modSource)
	}

	return out.String()
}

func activeOrStopped(active bool) string {
	if active {
		return "active"
	}

	return "stopped"
}

func audioOutputState(hostDisabled, hasPlayer bool, outputErr error) string {
	switch {
	case hostDisabled:
		return "disabled"
	case outputErr != nil:
		return fmt.Sprintf("unavailable (%v)", outputErr)
	case hasPlayer:
		return "host device ready"
	default:
		return "host device idle"
	}
}
