package terminalcontrol

import "regexp"

// Exact terminal protocol query replies are emulator traffic, not a human input line.
// In particular BusyBox/readline requests CPR while rendering its prompt, and vi/vim
// queries OSC 10/11 colors, DA, DECRPM, DCS, or XTWINOPS on startup.
// Focus/mouse reports and mixed/fragmented/unrecognized input stay conservative and are not exempted.
var statusReply = regexp.MustCompile(`^(?:\x1b\[(?:\??[0-9]+;[0-9]+R|[0-9]+n|[?>][0-9;]+c|\??[0-9]+;[0-9]+\$y|(?:4|6|8);[0-9]+;[0-9]+t)|\x1b\](?:4;[0-9]+|10|11|12);rgb:[0-9a-fA-F]{1,4}/[0-9a-fA-F]{1,4}/[0-9a-fA-F]{1,4}(?:\x07|\x1b\\)|\x1bP(?:>\||[01][+$]r)[\x20-\x7e]*\x1b\\)$`)

func isStatusReply(data []byte) bool { return statusReply.Match(data) }
