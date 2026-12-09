package cpu

import (
	"testing"

	"github.com/fran150/clementina-6502/pkg/components"
)

func TestNewInstructionSet(t *testing.T) {
	// Test creation of instruction set
	instructionSet := NewInstructionSet()

	// Test that instruction set is not nil
	if instructionSet == nil {
		t.Error("Expected non-nil instruction set")
	}

	// Test some known opcodes
	testCases := []struct {
		opcode   components.OpCode
		mnemonic components.Mnemonic
	}{
		{0xEA, NOP}, // NOP instruction
		{0xA9, LDA}, // LDA immediate
		{0x4C, JMP}, // JMP absolute
	}

	for _, tc := range testCases {
		instruction := instructionSet.GetByOpCode(tc.opcode)
		if instruction == nil {
			t.Errorf("Expected instruction for opcode %02X", tc.opcode)
			continue
		}
		if instruction.Mnemonic() != tc.mnemonic {
			t.Errorf("Opcode %02X: expected mnemonic %v, got %v",
				tc.opcode, tc.mnemonic, instruction.Mnemonic())
		}
	}
}

// TestUnusedOpCodes runs each of the W65C02S's 44 unused opcodes: each is a
// NOP that skips its operand bytes and takes the cycles WDC's data sheet
// gives. The bytes after the opcode are INX, so an operand run as code, or a
// NOP of the wrong length, shows in X.
func TestUnusedOpCodes(t *testing.T) {
	shapes := []struct {
		opcodes []uint8
		bytes   uint16
		cycles  uint64
	}{
		{[]uint8{0x03, 0x0B, 0x13, 0x1B, 0x23, 0x2B, 0x33, 0x3B, 0x43, 0x4B, 0x53, 0x5B, 0x63, 0x6B, 0x73, 0x7B,
			0x83, 0x8B, 0x93, 0x9B, 0xA3, 0xAB, 0xB3, 0xBB, 0xC3, 0xD3, 0xE3, 0xEB, 0xF3, 0xFB}, 1, 1},
		{[]uint8{0x02, 0x22, 0x42, 0x62, 0x82, 0xC2, 0xE2}, 2, 2},
		{[]uint8{0x44}, 2, 3},
		{[]uint8{0x54, 0xD4, 0xF4}, 2, 4},
		{[]uint8{0xDC, 0xFC}, 3, 4},
		{[]uint8{0x5C}, 3, 8},
	}

	count := 0
	for _, shape := range shapes {
		for _, op := range shape.opcodes {
			count++
			cpu, ram := newComputer()
			ram.Poke(0xC000, op)
			for a := uint16(0xC001); a < 0xC010; a++ {
				ram.Poke(a, 0xE8) // INX
			}

			// The NOP, then the first cycle of the INX after it: X untouched.
			runInstructionTest(cpu, ram, shape.cycles+1)
			if cpu.xRegister != 0 {
				t.Errorf("opcode %02X: an operand byte ran as code, or the NOP ended early", op)
			}
			// The INX's second cycle: exactly one INX has run, from the right address.
			runInstructionTest(cpu, ram, 1)
			if cpu.xRegister != 1 {
				t.Errorf("opcode %02X: X is %d after its %d cycles and one INX, want 1", op, cpu.xRegister, shape.cycles)
			}
			if want := 0xC000 + shape.bytes + 1; cpu.programCounter != want {
				t.Errorf("opcode %02X: PC is $%04X, want $%04X", op, cpu.programCounter, want)
			}
			if instructionSet.GetByOpCode(components.OpCode(op)).Mnemonic() != NOP {
				t.Errorf("opcode %02X: not a NOP", op)
			}
		}
	}
	if count != 44 {
		t.Fatalf("the table lists %d unused opcodes, want 44", count)
	}
}

func TestInstructionData(t *testing.T) {
	// Create a test instruction
	testInstruction := CpuInstructionData{
		opcode:      0xEA,
		mnemonic:    NOP,
		action:      actionNOP,
		addressMode: AddressModeImplicit,
	}

	// Test getter methods
	if testInstruction.OpCode() != components.OpCode(0xEA) {
		t.Errorf("Expected opcode 0xEA, got %02X", testInstruction.OpCode())
	}

	if testInstruction.Mnemonic() != NOP {
		t.Errorf("Expected mnemonic NOP, got %v", testInstruction.Mnemonic())
	}

	if testInstruction.AddressMode() != AddressModeImplicit {
		t.Errorf("Expected AddressModeImplicit, got %v",
			testInstruction.AddressMode())
	}
}

func TestInstructionSetCompleteness(t *testing.T) {
	instructionSet := NewInstructionSet()

	// Test that we have all valid opcodes implemented
	expectedInstructions := map[components.OpCode]bool{
		0xEA: true, // NOP
		0xA9: true, // LDA immediate
		0x4C: true, // JMP absolute
		// Add more known valid opcodes as needed
	}

	for opcode := range expectedInstructions {
		instruction := instructionSet.GetByOpCode(opcode)
		if instruction == nil {
			t.Errorf("Missing implementation for opcode %02X", opcode)
		}
	}
}
