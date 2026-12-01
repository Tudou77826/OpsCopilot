package terminalcontrol

import "testing"

func TestIsStatusReply(t *testing.T) {
	accepted := []string{
		"\x1b[2;6R",
		"\x1b[?2;6R",
		"\x1b[0n",
		"\x1b[?1;2c",
		"\x1b[>0;276;0c",
		"\x1b[?2004;2$y",
		"\x1b[4;600;800t",
		"\x1b[8;24;80t",
		"\x1b]10;rgb:ffff/ffff/ffff\x1b\\",
		"\x1b]11;rgb:0000/0000/0000\x07",
		"\x1b]4;1;rgb:cdcd/0000/0000\x1b\\",
		"\x1bP>|xterm.js(6.0.0)\x1b\\",
		"\x1bP1$r0m\x1b\\",
	}
	for _, sample := range accepted {
		if !isStatusReply([]byte(sample)) {
			t.Errorf("expected status reply to be accepted: %q", sample)
		}
	}

	rejected := []string{
		"",
		"\x1b",
		"\x1b[A",
		"\x1b[I",
		"\x1b[O",
		"\x1b[<0;12;5M",
		"\x1b[<0;12;5m",
		"\x1b[M !#",
		"\x1b[2;6R\n",
		"\x1b]11;rgb:0000/0000/0000\x07\n",
		"\x1bP>|bad\nline\x1b\\",
		":q\r",
		"ls\n",
	}
	for _, sample := range rejected {
		if isStatusReply([]byte(sample)) {
			t.Errorf("expected non-status input to be rejected: %q", sample)
		}
	}
}
