package mia

import (
	"sync"

	"github.com/fran150/clementina-6502/pkg/common"
	"github.com/fran150/clementina-6502/pkg/components"
	"github.com/fran150/clementina-6502/pkg/components/buses"
)

type emulated_mia struct {
	mu sync.Mutex

	addressBus *buses.BusConnector[uint8]
	dataBus    *buses.BusConnector[uint8]

	miaCS        buses.LineConnector
	reset        buses.LineConnector
	resetRequest buses.LineConnector
	writeEnable  buses.LineConnector
	irq          buses.LineConnector

	registers [miaRegisterCount]uint8
	// statusWord and errorWord hold MIA_STATUS and MIA_ERROR. They are copied
	// into registers only in normal mode (see setStatus and setCurrentError).
	statusWord uint16
	errorWord  uint16
	memory     []uint8
	indexes    [miaIndexCount]miaIndex
	errors     miaErrorQueue
	ctxStack   [miaCtxDepth]miaContext
	ctxDepth   int
	// trace is the bus event trace (console 'trace'); see console_diag.go.
	trace miaTraceState

	state                   miaState
	kernelIndex             uint32
	kernelLoadBottomAddress uint16
	kernelTargetAddress     uint16
	canUpdateKernelPointer  bool
	irqAsserted             bool
	cpuResetCycles          uint8
	resetRequestAsserted    bool
	resetReleasePending     bool
	stagedPhi2Hz            uint32
	requestedPhi2Hz         uint32
	appliedPhi2Hz           uint32
	speedChangeRequested    bool
	phi2HzChanged           func(uint32)
	execPaused              bool
	execPausedChanged       func(bool)

	// nowNs caches StepContext.T (nanoseconds since emulation start) from the
	// latest Tick so input services (e.g. key auto-repeat) can time their work
	// against the wall clock even though they also run off the UDP goroutine.
	nowNs  int64
	timing miaTimingState

	charsetName string
	paletteName string

	video miaVideoState

	input miaInputState

	audio miaAudioState

	sd miaSDState

	console miaConsoleState
}

// NewEmulatedMia creates a software implementation of the Clementina MIA chip.
func NewEmulatedMia() components.MiaChip {
	chip := &emulated_mia{
		addressBus:   buses.NewBusConnector[uint8](),
		dataBus:      buses.NewBusConnector[uint8](),
		miaCS:        buses.NewConnectorEnabledHigh(),
		reset:        buses.NewConnectorEnabledLow(),
		resetRequest: buses.NewConnectorEnabledLow(),
		writeEnable:  buses.NewConnectorEnabledLow(),
		irq:          buses.NewConnectorEnabledLow(),
		memory:       make([]uint8, miaRAMSize),

		state:                   miaStateLoader,
		kernelLoadBottomAddress: miaKernelLoadBottomAddress,
		kernelTargetAddress:     miaKernelTargetAddress,
		appliedPhi2Hz:           miaDefaultPhi2Hz,
		charsetName:             miaDefaultCharset,
		paletteName:             miaDefaultPalette,
	}

	chip.init()
	chip.wifiBoot()

	return chip
}

// NewEmulatedMiaWithVideoUDP creates an emulated MIA and starts its UDP video service.
func NewEmulatedMiaWithVideoUDP(bindAddress string) (components.MiaChip, error) {
	chip := NewEmulatedMia().(*emulated_mia)
	if err := chip.StartVideoUDP(bindAddress); err != nil {
		return nil, err
	}

	return chip, nil
}

// NewEmulatedMiaWithUDP creates an emulated MIA and starts its UDP video and
// Wi-Fi input services. An empty address disables the matching service.
func NewEmulatedMiaWithUDP(videoAddress, inputAddress string) (components.MiaChip, error) {
	chip := NewEmulatedMia().(*emulated_mia)

	if videoAddress != "" {
		if err := chip.StartVideoUDP(videoAddress); err != nil {
			return nil, err
		}
	}

	if inputAddress != "" {
		if err := chip.StartInputUDP(inputAddress); err != nil {
			chip.Close()
			return nil, err
		}

		// StartInputUDP runs after the initial reset, so the Wi-Fi source was
		// unavailable when the default input mode was first selected. Re-run the
		// input reset now that the listener is up so a Wi-Fi default takes effect.
		chip.mu.Lock()
		chip.inputResetRuntimeState()
		chip.mu.Unlock()
	}

	return chip, nil
}

// AddressBus returns the 5-bit MIA register address bus connector.
func (c *emulated_mia) AddressBus() *buses.BusConnector[uint8] {
	return c.addressBus
}

// DataBus returns the MIA data bus connector.
func (c *emulated_mia) DataBus() *buses.BusConnector[uint8] {
	return c.dataBus
}

// MiaCS returns the active-high MIA chip select connector.
func (c *emulated_mia) MiaCS() buses.LineConnector {
	return c.miaCS
}

// Reset returns the active-low CPU reset line driven by the MIA.
func (c *emulated_mia) Reset() buses.LineConnector {
	return c.reset
}

// ResetRequest returns the active-low input that asks MIA to reset the computer.
func (c *emulated_mia) ResetRequest() buses.LineConnector {
	return c.resetRequest
}

// WriteEnable returns the active-low write enable connector.
func (c *emulated_mia) WriteEnable() buses.LineConnector {
	return c.writeEnable
}

// Irq returns the active-low IRQ connector driven by the MIA.
func (c *emulated_mia) Irq() buses.LineConnector {
	return c.irq
}

// Peek returns a side-effect-free byte from the MIA register window.
func (c *emulated_mia) Peek(address uint16) uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.readRegister(uint8(address))
}

// Tick processes one bus cycle against the MIA register window.
func (c *emulated_mia) Tick(context *common.StepContext) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.nowNs = context.T

	if c.handleResetRequest() {
		c.driveIRQLine()
		return
	}

	c.speedService()
	c.inputService()
	c.audioCatchUp()
	c.audioSeqService()

	if !c.miaCS.Enabled() {
		c.driveIRQLine()
		return
	}

	address := c.addressBus.Read() & miaRegisterMask

	if c.writeEnable.Enabled() {
		data := c.dataBus.Read()
		c.traceBusEvent(address, data, true)
		if !c.normalReadOnlyWriteIgnored(address) {
			c.writeRegister(address, data)
		}
		c.afterWrite(address, data)
	} else {
		data := c.readRegister(address)
		c.dataBus.Write(data)
		c.traceBusEvent(address, data, false)
		c.afterRead(address)
	}

	c.driveIRQLine()
}

// PostTick completes the MIA cycle. The emulated MIA resolves its cycle during Tick.
func (c *emulated_mia) PostTick(context *common.StepContext) {}

// Close stops the background services and host resources owned by the emulated
// MIA. Each subsystem owns its own teardown helper in its own file; this is the
// orchestrator that runs them all.
func (c *emulated_mia) Close() {
	c.consoleClose()
	c.audioClose()
	c.sdClose()
	c.videoClose()
	c.inputClose()
}

// handleResetRequest applies the MIA-controlled system reset behavior.
func (c *emulated_mia) handleResetRequest() bool {
	resetRequested := c.resetRequest.Enabled()

	if resetRequested && !c.resetRequestAsserted {
		c.resetRequestAsserted = true
		c.resetReleasePending = false
		c.cpuResetCycles = 0
		c.init()
	}

	if resetRequested {
		c.driveResetLine(true)
		return true
	}

	if c.resetRequestAsserted {
		c.resetRequestAsserted = false
		c.scheduleCPUResetRelease()
	}

	if c.resetReleasePending && c.cpuResetCycles > 0 {
		c.cpuResetCycles--
	}

	if c.resetReleasePending && c.cpuResetCycles == 0 {
		c.resetReleasePending = false
	}

	cpuResetAsserted := c.resetReleasePending
	c.driveResetLine(cpuResetAsserted)

	return cpuResetAsserted
}

// scheduleCPUResetRelease keeps RESB asserted for the configured reset pulse length.
func (c *emulated_mia) scheduleCPUResetRelease() {
	c.resetReleasePending = true
	c.cpuResetCycles = miaCPUResetPulseCycles
}

// driveResetLine writes MIA's active-low CPU reset output.
func (c *emulated_mia) driveResetLine(asserted bool) {
	if c.reset.GetLine() == nil {
		return
	}

	c.reset.SetEnable(asserted)
}

// init initializes MIA internal state to match the Pico firmware startup path.
func (c *emulated_mia) init() {
	c.registers = [miaRegisterCount]uint8{}
	c.indexes = [miaIndexCount]miaIndex{}
	c.statusWord = 0
	c.errorWord = 0
	c.errors = miaErrorQueue{}
	c.ctxStack = [miaCtxDepth]miaContext{}
	c.ctxDepth = 0
	c.state = miaStateLoader
	c.canUpdateKernelPointer = false
	c.irqAsserted = false
	c.resetReleasePending = false
	c.cpuResetCycles = 0

	c.irqInit()
	c.speedResetRuntimeState()
	c.execResetRuntimeState()
	c.videoResetRuntimeState()
	c.resetSubsystems()
	c.fastLoaderInit()
}

// resetSubsystems brings the I/O subsystems to their runtime baseline. It is the
// single place that lists them, shared by the cold init path and the
// loader->normal transition, so adding a subsystem only touches one spot. (init
// additionally resets the video runtime state beforehand; here video is only
// re-enabled, matching the firmware.)
func (c *emulated_mia) resetSubsystems() {
	c.videoEnable()
	c.inputResetRuntimeState()
	c.timingReset()
	c.audioResetRuntimeState()
	c.sdResetRuntimeState()
}

// readRegister returns a byte from the 32-byte MIA register window.
func (c *emulated_mia) readRegister(address uint8) uint8 {
	return c.registers[address&miaRegisterMask]
}

// writeRegister stores a byte in the 32-byte MIA register window.
func (c *emulated_mia) writeRegister(address uint8, value uint8) {
	c.registers[address&miaRegisterMask] = value
}

// readRegisterWord returns a little-endian 16-bit value from adjacent registers.
func (c *emulated_mia) readRegisterWord(address uint8) uint16 {
	lsb := uint16(c.readRegister(address))
	msb := uint16(c.readRegister(address + 1))

	return lsb | (msb << 8)
}

// writeRegisterWord stores a little-endian 16-bit value in adjacent registers.
func (c *emulated_mia) writeRegisterWord(address uint8, value uint16) {
	c.writeRegister(address, uint8(value))
	c.writeRegister(address+1, uint8(value>>8))
}

// afterRead applies firmware side effects that happen after a CPU register read.
func (c *emulated_mia) afterRead(address uint8) {
	switch c.state {
	case miaStateLoader:
		if address == miaRegIdxASelector {
			c.canUpdateKernelPointer = true
		}
	case miaStateNormal:
		switch address {
		case miaRegIdxAPort:
			selector := c.readRegister(miaRegIdxASelector)
			c.writeRegister(miaRegIdxAPort, c.indexStepAndRead(selector, miaIndexWindowA))
		case miaRegIdxBPort:
			selector := c.readRegister(miaRegIdxBSelector)
			c.writeRegister(miaRegIdxBPort, c.indexStepAndRead(selector, miaIndexWindowB))
		case miaRegErrorLSB:
			c.errors.Consume(c)
		case miaRegIRQStatusLSB:
			c.irqClearStatus()
		case miaRegInputChar:
			c.inputOnCharRead()
		}
	}
}

// afterWrite applies firmware side effects that happen after a CPU register write.
func (c *emulated_mia) afterWrite(address uint8, data uint8) {
	switch c.state {
	case miaStateLoader:
		if address == miaRegIRQStatusMSB {
			c.advanceKernelLoader()
		}
	case miaStateNormal:
		c.afterNormalWrite(address, data)
	}
}

// afterNormalWrite dispatches normal-mode register write side effects.
func (c *emulated_mia) afterNormalWrite(address uint8, data uint8) {
	switch address {
	case miaRegIdxAPort:
		selector := c.readRegister(miaRegIdxASelector)
		c.indexWriteAndStep(selector, data, miaIndexWindowA)
		c.writeRegister(miaRegIdxAPort, c.indexRead(selector))
	case miaRegIdxASelector:
		c.writeRegister(miaRegIdxAPort, c.indexRead(data))
	case miaRegCfgSelector:
		c.writeRegister(miaRegCfgPort, c.getCfg(data))
	case miaRegCfgPort:
		c.setCfg(c.readRegister(miaRegCfgSelector), data)
	case miaRegIdxBPort:
		selector := c.readRegister(miaRegIdxBSelector)
		c.indexWriteAndStep(selector, data, miaIndexWindowB)
		c.writeRegister(miaRegIdxBPort, c.indexRead(selector))
	case miaRegIdxBSelector:
		c.writeRegister(miaRegIdxBPort, c.indexRead(data))
	case miaRegCmdTrigger:
		c.statusSet(miaStatusCmdRunning)
		c.executeCommand(c.readRegister(miaRegCmdTrigger), [3]uint8{
			c.readRegister(miaRegCmdParam1),
			c.readRegister(miaRegCmdParam2),
			c.readRegister(miaRegCmdParam3),
		})
	case miaRegIRQMaskLSB, miaRegIRQMaskMSB:
		c.irqEval()
	case miaRegContext:
		c.contextWrite(data)
	}
}

// normalReadOnlyWriteIgnored reports whether a normal-mode CPU write targets a
// register that MIA owns internally: the read-to-clear IRQ status register and
// the input status/char/count registers. Firmware keeps these read-only.
func (c *emulated_mia) normalReadOnlyWriteIgnored(address uint8) bool {
	if c.state != miaStateNormal {
		return false
	}

	switch address {
	case miaRegIRQStatusLSB, miaRegIRQStatusMSB,
		miaRegInputStatus, miaRegInputChar, miaRegInputCharCount:
		return true
	default:
		return false
	}
}

// advanceKernelLoader moves the boot-loader data register to the next kernel byte.
//
// Bottom-anchor rework (clementina-rom): ascending loader, mirroring mia.c's
// fast-loader in clementina-mia. kernelIndex counts 0..len(miaKernelData)-1,
// miaKernelData is read forward (matching the byte order it was linked in,
// since the image now starts at the fixed low address and grows upward)
// while the write-target register increments.
func (c *emulated_mia) advanceKernelLoader() {
	if !c.canUpdateKernelPointer {
		return
	}

	if c.kernelIndex < uint32(len(miaKernelData)) {
		c.writeRegister(miaRegIdxASelector, miaKernelData[c.kernelIndex])
		c.kernelIndex++
		c.writeRegisterWord(0x03, c.readRegisterWord(0x03)+1)
	} else {
		c.writeRegister(miaRegCmdTrigger, 0x00)
		c.enterNormalMode()
	}

	c.canUpdateKernelPointer = false
}

// enterNormalMode replaces the loader register window with normal MIA registers.
func (c *emulated_mia) enterNormalMode() {
	c.driveResetLine(true)

	// The status word and the error queue live outside the register window,
	// so they keep what happened during boot; they are copied in below.
	c.registers = [miaRegisterCount]uint8{}

	c.irqInit()
	c.speedResetRuntimeState()
	c.execResetRuntimeState()

	c.writeRegisterWord(miaRegResetVectorLSB, c.kernelTargetAddress)
	c.writeRegisterWord(miaRegNMIVectorLSB, c.kernelTargetAddress)
	c.writeRegisterWord(miaRegIRQVectorLSB, c.kernelTargetAddress)
	c.resetSubsystems()

	c.state = miaStateNormal
	c.statusSet(miaStatusMasterMode) // also copies the status word to $FFEA

	// Hand the errors queued during boot to the 6502: load the head error into
	// $FFEC and raise IRQ_ERROR again, since irqInit cleared it.
	c.setCurrentError(c.currentError())
	if c.status()&miaStatusErrors != 0 {
		c.irqSetFlag(miaIRQError)
	}
	c.scheduleCPUResetRelease()
}

// fastLoaderInit seeds the MIA register window with the Pico fast-loader program.
//
// Ascending loader (see advanceKernelLoader): the first byte sent is
// miaKernelData's first element, written to kernelLoadBottomAddress; each
// subsequent byte/address pair steps forward together.
func (c *emulated_mia) fastLoaderInit() {
	c.kernelIndex = 0

	c.writeRegister(miaRegIdxAPort, 0xA9)
	if len(miaKernelData) > 0 {
		c.writeRegister(miaRegIdxASelector, miaKernelData[c.kernelIndex])
		c.kernelIndex++
	}

	c.writeRegister(0x02, 0x8D)
	c.writeRegister(0x03, uint8(c.kernelLoadBottomAddress))
	c.writeRegister(miaRegIdxBPort, uint8(c.kernelLoadBottomAddress>>8))

	c.writeRegister(miaRegIdxBSelector, 0x8D)
	c.writeRegister(miaRegCmdParam1, 0xF1)
	c.writeRegister(miaRegCmdParam2, 0xFF)

	c.writeRegister(miaRegCmdParam3, 0x80)
	c.writeRegister(miaRegCmdTrigger, 0xF6)

	// $FFEA-$FFEC overlap MIA_STATUS and MIA_ERROR, which is why those two
	// words are only copied into the register window in normal mode.
	c.writeRegister(miaRegStatusLSB, 0x4C)
	c.writeRegister(miaRegStatusMSB, 0xEA)
	c.writeRegister(miaRegErrorLSB, 0xFF)

	c.writeRegister(miaRegResetVectorLSB, 0xE0)
	c.writeRegister(miaRegResetVectorMSB, 0xFF)
}
