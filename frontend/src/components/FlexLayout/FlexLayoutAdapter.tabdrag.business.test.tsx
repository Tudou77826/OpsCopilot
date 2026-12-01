/**
 * Tab 条拖拽边缘自动滚动业务用例（Issue #66 防护）。
 *
 * 标签超出一屏时，flexlayout 0.9 的拖拽不提供边缘滚动，靠边的标签拖不到。
 * 修复后：拖拽光标进入 Tab 条（.flexlayout__tabset_tabbar_inner）左右边缘带
 * 时按距离加速横向滚动，drop/dragend 后停止。
 */
import React from 'react';
import { render, fireEvent, createEvent, act, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import '@testing-library/jest-dom';
import { FlexLayoutAdapter, SessionStatus } from '@opscopilot/shell-terminal/ui';

vi.mock('@xterm/xterm', () => {
    return {
        Terminal: class {
            constructor() {
                return {
                    open: vi.fn(),
                    write: vi.fn(),
                    dispose: vi.fn(),
                    onData: vi.fn(),
                    onSelectionChange: vi.fn(() => ({ dispose: vi.fn() })),
                    attachCustomKeyEventHandler: vi.fn(),
                    getSelection: vi.fn(() => ''),
                    clearSelection: vi.fn(),
                    paste: vi.fn(),
                    loadAddon: vi.fn(),
                    onScroll: vi.fn(() => ({ dispose: vi.fn() })),
                    onWriteParsed: vi.fn(() => ({ dispose: vi.fn() })),
                    onResize: vi.fn(() => ({ dispose: vi.fn() })),
                    focus: vi.fn(),
                    refresh: vi.fn(),
                    scrollToBottom: vi.fn(),
                    cols: 80,
                    rows: 24,
                    options: { scrollback: 5000 },
                    buffer: {
                        onBufferChange: vi.fn(() => ({ dispose: vi.fn() })),
                        active: { viewportY: 0, baseY: 0, cursorY: 0, length: 1, getLine: vi.fn(() => null) },
                    },
                    registerMarker: vi.fn(() => ({ dispose: vi.fn() })),
                    registerDecoration: vi.fn(() => ({ dispose: vi.fn() })),
                };
            }
        },
    };
});
vi.mock('@xterm/addon-fit', () => ({ FitAddon: class { fit = vi.fn(); proposeDimensions = vi.fn(() => ({ cols: 80, rows: 24 })); } }));
vi.mock('@xterm/addon-search', () => ({ SearchAddon: class {
    findNext = vi.fn();
    findPrevious = vi.fn();
    clearDecorations = vi.fn();
    dispose = vi.fn();
    onDidChangeResults = vi.fn(() => ({ dispose: vi.fn() }));
} }));

beforeAll(() => {
    const RO = class { observe() {} unobserve() {} disconnect() {} };
    (global as any).ResizeObserver = (global as any).ResizeObserver ?? RO;
});

afterEach(() => {
    vi.restoreAllMocks();
});

function renderAdapter() {
    return render(
        <FlexLayoutAdapter
            terminals={[
                { id: 't1', title: 'conn-1', status: SessionStatus.CONNECTED },
                { id: 't2', title: 'conn-2', status: SessionStatus.CONNECTED },
            ]}
            onTerminalData={vi.fn()}
            terminalRefs={{ current: new Map() }}
            onCloseTerminal={vi.fn()}
            onRenameTerminal={vi.fn()}
            terminalRuntime={{} as any}
        />
    );
}

describe('主工作区标签类型隔离', () => {
    it('没有终端时可以打开数据库，关闭数据库不会断开终端', async () => {
        const closeTerminal = vi.fn();
        const focused = vi.fn();
        const props = { terminals: [], onTerminalData: vi.fn(), terminalRefs: { current: new Map() }, onCloseTerminal: closeTerminal, onRenameTerminal: vi.fn(), terminalRuntime: {} as any, onWorkspaceFocusChange: focused };
        const renderDatabase = () => <div>数据库内容</div>;
        const view = render(<FlexLayoutAdapter {...props} workspaces={[{ id: 'database', title: '数据库', request: 1, render: renderDatabase }]} />);
        await waitFor(() => expect(document.querySelector('[data-layout-path]')).toBeTruthy());
        expect(focused).toHaveBeenCalledWith('database');
        const title = document.querySelector('.flexlayout__tab_button_content')!;
        expect(title.textContent).toBe('数据库');
        const close = document.querySelector('.flexlayout__tab_button_trailing')!;
        fireEvent.click(close);
        expect(closeTerminal).not.toHaveBeenCalled();
        view.rerender(<FlexLayoutAdapter {...props} workspaces={[{ id: 'database', title: '数据库', request: 2, render: renderDatabase }]} />);
        await waitFor(() => expect(document.querySelector('.flexlayout__tab_button_content')?.textContent).toBe('数据库'));
        view.unmount();
    });
});

function tabStrip(): HTMLElement {
    const strip = document.querySelector('.flexlayout__tabset_tabbar_inner') as HTMLElement | null;
    expect(strip).toBeTruthy();
    return strip!;
}

// jsdom 无布局：注入溢出指标与条带矩形。
function mockStripMetrics(strip: HTMLElement) {
    Object.defineProperty(strip, 'scrollWidth', { configurable: true, value: 900 });
    Object.defineProperty(strip, 'clientWidth', { configurable: true, value: 300 });
    vi.spyOn(strip, 'getBoundingClientRect').mockReturnValue({
        left: 0, right: 300, top: 0, bottom: 30, width: 300, height: 30, x: 0, y: 0, toJSON: () => ({}),
    } as DOMRect);
}

// jsdom 的 DragEvent 不支持 clientX 初始化（真实浏览器无此问题），
// 用 createEvent + defineProperty 注入光标横坐标。
function dragOverAt(el: HTMLElement, clientX: number) {
    const ev = createEvent.dragOver(el, {});
    Object.defineProperty(ev, 'clientX', { value: clientX });
    fireEvent(el, ev);
}

// 用可控 rAF 手动驱动帧。
function frameDriver() {
    const pending = new Map<number, FrameRequestCallback>();
    let seed = 0;
    const rafSpy = vi.spyOn(window, 'requestAnimationFrame').mockImplementation(((cb: FrameRequestCallback) => {
        seed += 1;
        pending.set(seed, cb);
        return seed;
    }) as typeof window.requestAnimationFrame);
    const cafSpy = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation(((id: number) => {
        pending.delete(id);
    }) as typeof window.cancelAnimationFrame);
    const runFrames = async (n: number) => {
        await act(async () => {
            for (let i = 0; i < n; i++) {
                const cbs = [...pending.values()];
                pending.clear();
                cbs.forEach((cb) => cb(performance.now()));
            }
            await Promise.resolve();
        });
    };
    return {
        runFrames,
        restore: () => {
            rafSpy.mockRestore();
            cafSpy.mockRestore();
        },
    };
}

describe('Tab 条拖拽边缘自动滚动（#66）', () => {
    it('拖拽光标停在 Tab 条右侧边缘带时向右滚动，dragend 后停止', async () => {
        const driver = frameDriver();
        try {
            const { container } = renderAdapter();
            const strip = tabStrip();
            mockStripMetrics(strip);

            dragOverAt(strip, 280); // 距右边缘 20px < 60px 边缘带

            await driver.runFrames(2);
            expect(strip.scrollLeft).toBeGreaterThan(0);
            const scrolled = strip.scrollLeft;

            fireEvent.dragEnd(container.firstElementChild as HTMLElement);
            await driver.runFrames(2);
            expect(strip.scrollLeft).toBe(scrolled);
        } finally {
            driver.restore();
        }
    });

    it('拖拽光标停在 Tab 条左侧边缘带时向左滚动', async () => {
        const driver = frameDriver();
        try {
            renderAdapter();
            const strip = tabStrip();
            mockStripMetrics(strip);
            strip.scrollLeft = 100;

            dragOverAt(strip, 20); // 距左边缘 20px

            await driver.runFrames(2);
            expect(strip.scrollLeft).toBeLessThan(100);
        } finally {
            driver.restore();
        }
    });

    it('光标在 Tab 条中部时不滚动', async () => {
        const driver = frameDriver();
        try {
            renderAdapter();
            const strip = tabStrip();
            mockStripMetrics(strip);

            dragOverAt(strip, 150);

            await driver.runFrames(2);
            expect(strip.scrollLeft).toBe(0);
        } finally {
            driver.restore();
        }
    });

    it('拖拽光标不在 Tab 条上时不启动滚动', async () => {
        const driver = frameDriver();
        try {
            const { container } = renderAdapter();
            const strip = tabStrip();
            mockStripMetrics(strip);

            // 派发到布局容器（Tab 条外）
            dragOverAt(container.firstElementChild as HTMLElement, 280);

            await driver.runFrames(2);
            expect(strip.scrollLeft).toBe(0);
        } finally {
            driver.restore();
        }
    });
});

describe('页签拖拽移出窗口后不污染外部文件拖入（#84）', () => {
    function makeTabDragDataTransfer() {
        return {
            types: ['text/plain'],
            setData: vi.fn(),
            setDragImage: vi.fn(),
            effectAllowed: 'copyMove',
            dropEffect: 'move',
        };
    }

    function dispatchDragWithTransfer(
        target: HTMLElement,
        type: 'dragstart' | 'dragenter' | 'dragover' | 'dragleave' | 'drop' | 'dragend',
        dataTransfer: Record<string, unknown>,
        coords?: { clientX: number; clientY: number },
    ) {
        const ev = new Event(type, { bubbles: true, cancelable: true });
        Object.defineProperty(ev, 'dataTransfer', { value: dataTransfer });
        if (coords) {
            Object.defineProperty(ev, 'clientX', { value: coords.clientX });
            Object.defineProperty(ev, 'clientY', { value: coords.clientY });
        }
        fireEvent(target, ev);
        return ev;
    }

    it('拖页签移出窗口以 dragend 结束后，外部拖入文件不会触发分屏遮罩', () => {
        renderAdapter();
        const tabButton = document.querySelector('.flexlayout__tab_button') as HTMLElement | null;
        const layoutRoot = document.querySelector('.flexlayout__layout') as HTMLElement | null;
        expect(tabButton).toBeTruthy();
        expect(layoutRoot).toBeTruthy();

        // 1. 开始拖拽页签，触发 flexlayout 写入静态 DragDropManager.dragState
        dispatchDragWithTransfer(tabButton!, 'dragstart', makeTabDragDataTransfer(), { clientX: 40, clientY: 15 });
        // 2. 鼠标移出窗口并在窗口外松手：仅触发 dragend（无 drop），且 TabButton.onDragEnd 会 stopPropagation
        dispatchDragWithTransfer(tabButton!, 'dragend', makeTabDragDataTransfer());

        // 3. 随后用户从 OS 拖入外部文件到主区域
        const externalDt = { types: ['Files'], files: [new File(['log'], 'app.log')] };
        dispatchDragWithTransfer(layoutRoot!, 'dragenter', externalDt, { clientX: 200, clientY: 200 });
        dispatchDragWithTransfer(layoutRoot!, 'dragover', externalDt, { clientX: 200, clientY: 200 });

        // 不应出现任何 flexlayout 分屏预览遮罩或边缘停靠指示器
        expect(document.querySelector('.flexlayout__outline_rect')).toBeNull();
        expect(document.querySelector('.flexlayout__edge_rect')).toBeNull();

        // 松开外部文件后仍无残留遮罩
        dispatchDragWithTransfer(layoutRoot!, 'drop', externalDt, { clientX: 200, clientY: 200 });
        expect(document.querySelector('.flexlayout__outline_rect')).toBeNull();
    });

    it('即使窗口外松手丢失了 dragend，外部拖入文件时也会先清理残留 dragState 且不出现分屏遮罩', () => {
        renderAdapter();
        const tabButton = document.querySelector('.flexlayout__tab_button') as HTMLElement | null;
        const layoutRoot = document.querySelector('.flexlayout__layout') as HTMLElement | null;
        expect(tabButton).toBeTruthy();
        expect(layoutRoot).toBeTruthy();

        // 模拟 WebView2 拖出窗口后丢失 dragend 的极端情况
        dispatchDragWithTransfer(tabButton!, 'dragstart', makeTabDragDataTransfer(), { clientX: 40, clientY: 15 });

        const externalDt = { types: ['Files'], files: [new File(['zip'], 'bundle.zip')] };
        dispatchDragWithTransfer(layoutRoot!, 'dragenter', externalDt, { clientX: 220, clientY: 180 });
        dispatchDragWithTransfer(layoutRoot!, 'dragover', externalDt, { clientX: 220, clientY: 180 });
        dispatchDragWithTransfer(layoutRoot!, 'drop', externalDt, { clientX: 220, clientY: 180 });

        expect(document.querySelector('.flexlayout__outline_rect')).toBeNull();
        expect(document.querySelector('.flexlayout__edge_rect')).toBeNull();
    });
});
