package mia

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/fran150/clementina-6502/assets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmulatedMiaVideoStartupConfiguresIndexesFontAndDirtyTracking(t *testing.T) {
	circuit := newEmulatedMiaTestCircuit()
	chip := circuit.chip
	chip.state = miaStateNormal

	assert.Equal(t, uint8(miaVideoLayoutVersion), chip.memory[miaVideoLocalVersionOffset])
	// The default charset is clascii, as on the MIA firmware: a full CHR dump,
	// already in MIA pixel order (no per-byte reversal), loaded flat.
	require.Equal(t, "clascii", miaDefaultCharset)
	charset, err := assets.MiaCharset(miaDefaultCharset)
	require.NoError(t, err)
	assert.Equal(t, charset, chip.memory[miaVideoCHROffset:miaVideoCHROffset+len(charset)])
	palette, err := assets.MiaPalette(miaDefaultPalette)
	require.NoError(t, err)
	require.Equal(t, miaPaletteSize, len(palette))
	assert.Equal(t, palette, chip.memory[miaVideoPaletteOffset:miaVideoPaletteOffset+miaPaletteSize])
	assert.Len(t, chip.videoScanDirtyPages(chip.video.activeMap), miaVideoSyncPageCount)
	assert.Equal(t, miaIndex{
		currentAddr: 0x00024,
		defaultAddr: 0x00024,
		limitAddr:   0x00026,
		step:        1,
		flags:       (1 << miaIndexFlagReadStep) | (1 << miaIndexFlagWriteStep) | (1 << miaIndexFlagWrap),
	}, chip.indexes[0x83])
	assert.Equal(t, uint32(miaVideoOAMOffset+31*5), chip.indexes[0xDF].defaultAddr)
	assert.Equal(t, uint32(miaVideoOAMOffset+32*5), chip.indexes[0xDF].limitAddr)

	chip.videoClearDirtyMaps()
	circuit.write(miaRegIdxASelector, 0x83)
	circuit.write(miaRegIdxAPort, 0x34)
	circuit.write(miaRegIdxAPort, 0x12)

	assert.Equal(t, uint8(0x34), chip.memory[0x00024])
	assert.Equal(t, uint8(0x12), chip.memory[0x00025])
	assert.True(t, chip.videoPageDirty(chip.video.activeMap, 1))
	assert.False(t, chip.videoPageDirty(chip.video.activeMap, 0))
}

func TestEmulatedMiaVideoCore0WritesUseTheirOwnDirtyMap(t *testing.T) {
	chip := NewEmulatedMia().(*emulated_mia)
	chip.videoClearDirtyMaps()

	// The mode byte is written by a command, as on the firmware's core 0.
	chip.videoSetMode(1)
	page := uint16(miaVideoModeOffset >> miaVideoPageShift)
	assert.True(t, chip.videoPageDirty(miaVideoCore0DirtyMap, page))
	assert.False(t, chip.videoHasDirtyPages(chip.video.activeMap))

	// A frame request sees core 0's map and merges it into the pending map.
	chip.mu.Lock()
	chip.videoHandleRequestFrameNoPending(1, 0, nil)
	chip.mu.Unlock()
	assert.True(t, chip.video.pendingValid)
	assert.Equal(t, []uint16{page}, chip.video.pendingPages)
	assert.False(t, chip.videoHasDirtyPages(miaVideoCore0DirtyMap))
}

func TestEmulatedMiaVideoUDPFullRefreshAckAndEmptyRequest(t *testing.T) {
	chip := NewEmulatedMia().(*emulated_mia)
	require.NoError(t, chip.StartVideoUDP("127.0.0.1:0"))
	defer chip.Close()

	client, serverAddr := newMiaVideoUDPClient(t, chip.VideoUDPAddress())
	defer client.Close()

	chip.mu.Lock()
	chip.memory[miaVideoRenderControlOffset] = 0xAA
	chip.memory[miaVideoRenderControlOffset+1] = 0xBB
	chip.mu.Unlock()

	sendMiaVideoPacket(t, client, serverAddr, buildMiaVideoClientPacket(miaVideoPacketHello, 0, 1, 0, 0, nil))
	welcomeHeader, _ := readMiaVideoPacket(t, client)
	require.Equal(t, uint8(miaVideoPacketWelcome), welcomeHeader.packetType)
	require.NotZero(t, welcomeHeader.sessionID)
	assert.Equal(t, uint32(1), welcomeHeader.ack)

	requestPayload := make([]byte, 4)
	sendMiaVideoPacket(t, client, serverAddr, buildMiaVideoClientPacket(miaVideoPacketRequestFrame, welcomeHeader.sessionID, 2, 0, 0x1234, requestPayload))

	firstFrameHeader, firstFramePayload := readMiaVideoPacket(t, client)
	require.Equal(t, uint8(miaVideoPacketFrameData), firstFrameHeader.packetType)
	require.Equal(t, uint16(0x1234), firstFrameHeader.requestID)
	require.Equal(t, uint32(1), firstFrameHeader.frameID)
	require.Equal(t, uint16(154), firstFrameHeader.chunkCount)
	require.Equal(t, uint16(0), firstFrameHeader.chunkIndex)
	require.Equal(t, uint16(miaVideoRecordsPerChunk*miaVideoPageRecordSize), firstFrameHeader.payloadLen)
	assert.Equal(t, uint16(1), binary.LittleEndian.Uint16(firstFramePayload[0:2]))
	assert.Equal(t, []byte{0xAA, 0xBB}, firstFramePayload[2:4])

	for i := 1; i < int(firstFrameHeader.chunkCount); i++ {
		frameHeader, _ := readMiaVideoPacket(t, client)
		require.Equal(t, uint8(miaVideoPacketFrameData), frameHeader.packetType)
		assert.Equal(t, uint16(i), frameHeader.chunkIndex)
		assert.Equal(t, firstFrameHeader.frameID, frameHeader.frameID)
	}

	sendMiaVideoPacket(t, client, serverAddr, buildMiaVideoClientPacket(miaVideoPacketAckResponse, welcomeHeader.sessionID, 3, firstFrameHeader.frameID, 0x1234, nil))
	require.Eventually(t, func() bool {
		chip.mu.Lock()
		defer chip.mu.Unlock()
		return !chip.video.pendingValid &&
			chip.video.clientFrameID == firstFrameHeader.frameID &&
			chip.status()&(miaStatusVideoRequested|miaStatusVideoSent) == 0 &&
			chip.irqStatus()&miaIRQVideoAcked == miaIRQVideoAcked
	}, time.Second, time.Millisecond)

	chip.mu.Lock()
	chip.irqClearStatus()
	assert.Zero(t, chip.irqStatus()&miaIRQVideoAcked)
	chip.mu.Unlock()

	binary.LittleEndian.PutUint32(requestPayload, firstFrameHeader.frameID)
	sendMiaVideoPacket(t, client, serverAddr, buildMiaVideoClientPacket(miaVideoPacketRequestFrame, welcomeHeader.sessionID, 4, 0, 0x1235, requestPayload))
	statusHeader, statusPayload := readMiaVideoPacket(t, client)
	require.Equal(t, uint8(miaVideoPacketStatus), statusHeader.packetType)
	assert.Equal(t, uint16(0x1235), statusHeader.requestID)
	assert.Equal(t, uint16(miaVideoStatusNoDirtyPages), binary.LittleEndian.Uint16(statusPayload[0:2]))
}

// TestEmulatedMiaVideoMalformedPacketInSessionSendsProtocolError verifies that a
// datagram with a valid magic/version and a matching session, but a header that
// fails full validation, elicits a protocol-error status and tears down the
// session (mirrors firmware video_protocol_error_for_malformed).
func TestEmulatedMiaVideoMalformedPacketInSessionSendsProtocolError(t *testing.T) {
	chip := NewEmulatedMia().(*emulated_mia)
	require.NoError(t, chip.StartVideoUDP("127.0.0.1:0"))
	defer chip.Close()

	client, serverAddr := newMiaVideoUDPClient(t, chip.VideoUDPAddress())
	defer client.Close()

	sendMiaVideoPacket(t, client, serverAddr, buildMiaVideoClientPacket(miaVideoPacketHello, 0, 1, 0, 0, nil))
	welcomeHeader, _ := readMiaVideoPacket(t, client)
	require.Equal(t, uint8(miaVideoPacketWelcome), welcomeHeader.packetType)

	// Claim 4 payload bytes that are not actually present: this fails header
	// validation while still being recognizably part of the active session.
	malformed := buildMiaVideoClientPacket(miaVideoPacketRequestFrame, welcomeHeader.sessionID, 2, 0, 0x1234, nil)
	binary.LittleEndian.PutUint16(malformed[26:28], 4)
	sendMiaVideoPacket(t, client, serverAddr, malformed)

	statusHeader, statusPayload := readMiaVideoPacket(t, client)
	require.Equal(t, uint8(miaVideoPacketStatus), statusHeader.packetType)
	assert.Equal(t, uint16(0x1234), statusHeader.requestID)
	assert.Equal(t, uint16(miaVideoStatusProtocolErr), binary.LittleEndian.Uint16(statusPayload[0:2]))

	chip.mu.Lock()
	assert.False(t, chip.video.sessionActive)
	chip.mu.Unlock()
}

func newMiaVideoUDPClient(t *testing.T, serverAddress string) (*net.UDPConn, *net.UDPAddr) {
	t.Helper()

	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)

	serverAddr, err := net.ResolveUDPAddr("udp4", serverAddress)
	require.NoError(t, err)

	return client, serverAddr
}

func sendMiaVideoPacket(t *testing.T, client *net.UDPConn, serverAddr *net.UDPAddr, packet []byte) {
	t.Helper()

	_, err := client.WriteToUDP(packet, serverAddr)
	require.NoError(t, err)
}

func readMiaVideoPacket(t *testing.T, client *net.UDPConn) (miaVideoHeader, []byte) {
	t.Helper()

	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, miaVideoUDPPayloadSize)
	n, _, err := client.ReadFromUDP(buf)
	require.NoError(t, err)

	header, payload, ok := parseMiaVideoTestPacket(buf[:n])
	require.True(t, ok)

	return header, payload
}

func buildMiaVideoClientPacket(packetType uint8, sessionID uint32, seq uint32, frameID uint32, requestID uint16, payload []byte) []byte {
	packet := make([]byte, miaVideoHeaderSize, miaVideoHeaderSize+len(payload))
	binary.LittleEndian.PutUint16(packet[0:2], miaVideoMagic)
	packet[2] = miaVideoVersion
	packet[3] = packetType
	binary.LittleEndian.PutUint32(packet[4:8], sessionID)
	binary.LittleEndian.PutUint32(packet[8:12], seq)
	binary.LittleEndian.PutUint32(packet[16:20], frameID)
	binary.LittleEndian.PutUint16(packet[20:22], requestID)
	binary.LittleEndian.PutUint16(packet[26:28], uint16(len(payload)))
	packet = append(packet, payload...)

	return packet
}

func parseMiaVideoTestPacket(packet []byte) (miaVideoHeader, []byte, bool) {
	if len(packet) < miaVideoHeaderSize {
		return miaVideoHeader{}, nil, false
	}

	header := miaVideoHeader{
		packetType: packet[3],
		sessionID:  binary.LittleEndian.Uint32(packet[4:8]),
		seq:        binary.LittleEndian.Uint32(packet[8:12]),
		ack:        binary.LittleEndian.Uint32(packet[12:16]),
		frameID:    binary.LittleEndian.Uint32(packet[16:20]),
		requestID:  binary.LittleEndian.Uint16(packet[20:22]),
		chunkIndex: binary.LittleEndian.Uint16(packet[22:24]),
		chunkCount: binary.LittleEndian.Uint16(packet[24:26]),
		payloadLen: binary.LittleEndian.Uint16(packet[26:28]),
	}

	return header, packet[miaVideoHeaderSize:], int(header.payloadLen) == len(packet)-miaVideoHeaderSize
}

// TestVideoLoadFontFlatFullChrDump verifies the clascii format - a 49152-byte
// full CHR dump (8 banks x 6144) - loads flat into the CHR region rather than
// being misread as plane-0 blocks. The whole image must land verbatim starting
// at miaVideoCHROffset, and bank 1 plane 0 must come from its true offset in the
// file (block 1 = bank 0 plane 1, NOT bank 1 plane 0) - the distinguishing case.
func TestVideoLoadFontFlatFullChrDump(t *testing.T) {
	chip := newEmulatedMiaTestCircuit().chip

	font, err := assets.MiaCharset("clascii")
	require.NoError(t, err)
	require.Equal(t, 8*miaCHRBankSize, len(font), "clascii must be a full 8-bank CHR dump")

	chip.charsetName = "clascii"
	chip.videoLoadDefaultFont()

	dst := chip.memory[miaVideoCHROffset : miaVideoCHROffset+len(font)]
	assert.Equal(t, font, dst, "full CHR dump must load flat")
	// Bank 1 plane 0 lives at file offset miaCHRBankSize, not miaCharsetPlaneSize.
	assert.Equal(t,
		font[miaCHRBankSize],
		chip.memory[miaVideoCHROffset+miaCHRBankSize],
		"bank 1 plane 0 must come from the full-bank offset")
}

// TestVideoLoadFontPlaneZeroBlocks verifies the openroms format: 2048-byte
// blocks, block i into plane 0 of CHR bank i.
func TestVideoLoadFontPlaneZeroBlocks(t *testing.T) {
	chip := newEmulatedMiaTestCircuit().chip

	font, err := assets.MiaCharset("openroms")
	require.NoError(t, err)
	require.Equal(t, 2*miaCharsetPlaneSize, len(font), "openroms must be two plane-0 blocks")

	require.NoError(t, chip.SetCharset("openroms"))
	clear(chip.memory[miaVideoCHROffset : miaVideoCHROffset+8*miaCHRBankSize])
	chip.videoLoadDefaultFont()

	assert.Equal(t, font[:miaCharsetPlaneSize],
		chip.memory[miaVideoCHROffset:miaVideoCHROffset+miaCharsetPlaneSize], "block 0 into bank 0 plane 0")
	assert.Equal(t, font[miaCharsetPlaneSize:],
		chip.memory[miaVideoCHROffset+miaCHRBankSize:miaVideoCHROffset+miaCHRBankSize+miaCharsetPlaneSize], "block 1 into bank 1 plane 0")
}

// An unknown charset or palette name is an error, not a silent fallback, and
// keeps the selection as it was; an empty name selects the default.
func TestVideoSetCharsetAndPaletteRejectUnknownNames(t *testing.T) {
	chip := newEmulatedMiaTestCircuit().chip

	require.NoError(t, chip.SetCharset("openroms"))
	assert.Error(t, chip.SetCharset("nosuchfont"))
	assert.Equal(t, "openroms", chip.charsetName)
	require.NoError(t, chip.SetCharset(""))
	assert.Equal(t, miaDefaultCharset, chip.charsetName)

	assert.Error(t, chip.SetPalette("nosuchpalette"))
	assert.Equal(t, miaDefaultPalette, chip.paletteName)
	require.NoError(t, chip.SetPalette(""))
	assert.Equal(t, miaDefaultPalette, chip.paletteName)
}

// TestClasciiReverseBankIsExactReverse pins the charset rule the kernel relies
// on for reverse text (ESC R / CHR_ALT): bank 1 plane 0 holds every bank 0
// plane 0 glyph with ink and paper swapped, so every glyph reverses, blanks
// included. The same image ships as MIA's charsets/clascii.bin and is drawn in
// clementina-rom tools/clascii.mtb.
func TestClasciiReverseBankIsExactReverse(t *testing.T) {
	font, err := assets.MiaCharset("clascii")
	require.NoError(t, err)

	for glyph := 0; glyph < 256; glyph++ {
		for row := 0; row < 8; row++ {
			normal := font[glyph*8+row]
			reversed := font[miaCHRBankSize+glyph*8+row]
			require.Equalf(t, normal^0xFF, reversed, "glyph $%02X row %d", glyph, row)
		}
	}
}

// Video pre-configures $C0-$DF as the 32 direct OAM sprite indexes. Audio and
// SD/FS configure their own fixed indexes afterwards, so any ID they share with
// that range silently steals sprites from the 6502. Every subsystem's fixed
// indexes must stay pairwise distinct and clear of the OAM range.
func TestEmulatedMiaFixedIndexesDoNotOverlapVideoOAM(t *testing.T) {
	circuit := newEmulatedMiaTestCircuit()
	chip := circuit.chip
	chip.state = miaStateNormal

	for i := 0; i < 32; i++ {
		entry := chip.indexes[0xC0+i]
		assert.Equal(t, uint32(miaVideoOAMOffset+i*5), entry.defaultAddr, "OAM sprite %d default address", i)
		assert.Equal(t, uint32(miaVideoOAMOffset+(i+1)*5), entry.limitAddr, "OAM sprite %d limit address", i)
	}

	owners := map[uint8]string{}
	claim := func(owner string, ids ...uint8) {
		for _, id := range ids {
			assert.False(t, id >= 0xC0 && id <= 0xDF, "%s index $%02X falls inside the $C0-$DF OAM range", owner, id)
			prev, taken := owners[id]
			assert.False(t, taken, "%s index $%02X is already used by %s", owner, id, prev)
			owners[id] = owner
		}
	}
	claim("audio",
		miaAudioIndexAll, miaAudioIndexVoice0, miaAudioIndexVoice1, miaAudioIndexVoice2,
		miaAudioIndexVoice3, miaAudioIndexHeader, miaAudioIndexFilter,
		miaAudioIndexSeqVoice0, miaAudioIndexSeqVoice1, miaAudioIndexSeqVoice2, miaAudioIndexSeqVoice3)
	claim("sd/fs",
		miaSDIndexControl, miaSDIndexSector, miaFSIndexPath, miaFSIndexDirEntry,
		miaFSIndexTransfer, miaFSIndexPath2)

	// The audio indexes must actually be installed where the constants say.
	assert.Equal(t, uint32(miaAudioStateOffset), chip.indexes[miaAudioIndexAll].defaultAddr)
	assert.Equal(t, uint32(miaAudioVoiceOffset(0)), chip.indexes[miaAudioIndexVoice0].defaultAddr)
}
