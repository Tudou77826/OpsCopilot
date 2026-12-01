const TERMINAL_STATUS_REPLY_RE = /^(?:\x1b\[(?:\??[0-9]+;[0-9]+R|[0-9]+n|[?>][0-9;]+c|\??[0-9]+;[0-9]+\$y|(?:4|6|8);[0-9]+;[0-9]+t)|\x1b\](?:4;[0-9]+|10|11|12);rgb:[0-9a-fA-F]{1,4}\/[0-9a-fA-F]{1,4}\/[0-9a-fA-F]{1,4}(?:\x07|\x1b\\)|\x1bP(?:>\||[01][+$]r)[\x20-\x7e]*\x1b\\)$/;

const TERMINAL_LOCAL_EVENT_RE = /^(?:\x1b\[[IO]|\x1b\[<[0-9]+;[0-9]+;[0-9]+[Mm]|\x1b\[[0-9]+;[0-9]+;[0-9]+M|\x1b\[M[\x20-\xff]{3})$/;

function exactMatch(re: RegExp, data: string): boolean {
    const match = re.exec(data);
    // JavaScript's $ also matches before a final newline; that newline would
    // be user input, so require an exact whole-string match as the Go gate does.
    return match !== null && match[0] === data;
}

/** Match only complete protocol query replies, never mixed input or cursor keys. */
export function isTerminalStatusReply(data: string): boolean {
    return exactMatch(TERMINAL_STATUS_REPLY_RE, data);
}

/**
 * Match per-pane local terminal events (focus in/out, mouse reports) that belong
 * only to the active PTY and must never be broadcast to other terminals, while
 * remaining excluded from terminalcontrol's status-reply exemption.
 */
export function isTerminalLocalEvent(data: string): boolean {
    return exactMatch(TERMINAL_LOCAL_EVENT_RE, data);
}

/** True when terminal onData traffic must stay local to its originating PTY. */
export function shouldKeepTerminalDataLocal(data: string): boolean {
    return isTerminalStatusReply(data) || isTerminalLocalEvent(data);
}
