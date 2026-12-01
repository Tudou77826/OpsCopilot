import { describe, expect, it } from 'vitest';
import {
    isTerminalLocalEvent,
    isTerminalStatusReply,
    shouldKeepTerminalDataLocal,
} from '../../../../frontend-shell/src/ui/Terminal/statusReplies';

describe('终端协议回复、本窗口事件与人工输入分离', () => {
    const statusReplies = [
        '\x1b[2;6R',
        '\x1b[?2;6R',
        '\x1b[0n',
        '\x1b[?1;2c',
        '\x1b[>0;276;0c',
        '\x1b[?2004;2$y',
        '\x1b[20;1$y',
        '\x1b[4;600;800t',
        '\x1b[6;16;8t',
        '\x1b[8;24;80t',
        '\x1b]10;rgb:ffff/ffff/ffff\x1b\\',
        '\x1b]11;rgb:0000/0000/0000\x07',
        '\x1b]12;rgb:1e1e/1e1e/1e1e\x1b\\',
        '\x1b]4;1;rgb:cdcd/0000/0000\x1b\\',
        '\x1bP>|xterm.js(6.0.0)\x1b\\',
        '\x1bP1$r0m\x1b\\',
        '\x1bP0+r\x1b\\',
    ];

    const localEvents = [
        '\x1b[I',
        '\x1b[O',
        '\x1b[<0;12;5M',
        '\x1b[<0;12;5m',
        '\x1b[<64;10;20M',
        '\x1b[32;12;5M',
        '\x1b[M !#',
    ];

    const userInputs = [
        '\x1b',
        '\x1b[A',
        '\x1b[B',
        '\x1b[C',
        '\x1b[D',
        '\x1b[2;',
        'i',
        ':q\r',
        ':wq\r',
        ':q!\r',
        'ZZ',
        '\x1b[2;6Rls\n',
        '\x1b[2;6R\n',
        '\x1b]11;rgb:0000/0000/0000\x07:q\r',
        '\x1b[I:q\r',
        '\x1b[<0;12;5M\n',
        'ls\n',
        '',
    ];

    it('仅豁免完整协议查询回包，焦点/鼠标事件与人工输入不进入状态回包豁免', () => {
        for (const input of statusReplies) expect(isTerminalStatusReply(input), JSON.stringify(input)).toBe(true);
        for (const input of [...localEvents, ...userInputs]) expect(isTerminalStatusReply(input), JSON.stringify(input)).toBe(false);
    });

    it('仅匹配焦点与鼠标报告为本窗口事件', () => {
        for (const input of localEvents) expect(isTerminalLocalEvent(input), JSON.stringify(input)).toBe(true);
        for (const input of [...statusReplies, ...userInputs]) expect(isTerminalLocalEvent(input), JSON.stringify(input)).toBe(false);
    });

    it('广播路由仅把协议回包与本窗口事件留在本地，vi 编辑与退出按键仍正常广播', () => {
        for (const input of [...statusReplies, ...localEvents]) expect(shouldKeepTerminalDataLocal(input), JSON.stringify(input)).toBe(true);
        for (const input of userInputs) expect(shouldKeepTerminalDataLocal(input), JSON.stringify(input)).toBe(false);
    });
});
