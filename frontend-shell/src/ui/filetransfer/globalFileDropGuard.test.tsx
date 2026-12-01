import React from 'react';
import { render } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { GlobalFileDropGuard, isFileOrUriDrag } from './globalFileDropGuard';

function dispatchDragEvent(
    target: EventTarget,
    type: 'dragover' | 'drop',
    dataTransfer: Partial<DataTransfer> | null,
): Event {
    const event = new Event(type, { bubbles: true, cancelable: true });
    if (dataTransfer !== null) {
        Object.defineProperty(event, 'dataTransfer', { value: dataTransfer });
    }
    target.dispatchEvent(event);
    return event;
}

describe('GlobalFileDropGuard (Issue #84)', () => {
    it('prevents browser default navigation/download for external files even when FilesPanel is not mounted', () => {
        const view = render(<GlobalFileDropGuard />);
        const host = document.createElement('div');
        document.body.appendChild(host);
        const childDropSpy = vi.fn();
        host.addEventListener('drop', childDropSpy);

        try {
            const dragOver = dispatchDragEvent(host, 'dragover', { types: ['Files'] });
            const drop = dispatchDragEvent(host, 'drop', { types: ['Files'] });

            expect(dragOver.defaultPrevented).toBe(true);
            expect(drop.defaultPrevented).toBe(true);
            // 捕获阶段不 stopPropagation，保证下游 FilesPanel / Wails OnFileDrop 仍能收到事件
            expect(childDropSpy).toHaveBeenCalledTimes(1);
        } finally {
            host.remove();
            view.unmount();
        }
    });

    it('prevents browser defaults for text/uri-list and internal local-file drags', () => {
        const view = render(<GlobalFileDropGuard />);
        try {
            const uriDragOver = dispatchDragEvent(document.body, 'dragover', { types: ['text/uri-list'] });
            const uriDrop = dispatchDragEvent(document.body, 'drop', { types: ['text/uri-list'] });
            const localDrop = dispatchDragEvent(document.body, 'drop', {
                types: ['application/x-opscopilot-local-file'],
            });

            expect(uriDragOver.defaultPrevented).toBe(true);
            expect(uriDrop.defaultPrevented).toBe(true);
            expect(localDrop.defaultPrevented).toBe(true);
        } finally {
            view.unmount();
        }
    });

    it('does not intercept plain-text internal drags such as tab or session-tree drags', () => {
        const view = render(<GlobalFileDropGuard />);
        try {
            const tabDragOver = dispatchDragEvent(document.body, 'dragover', { types: ['text/plain'] });
            const tabDrop = dispatchDragEvent(document.body, 'drop', { types: ['text/plain'] });

            expect(tabDragOver.defaultPrevented).toBe(false);
            expect(tabDrop.defaultPrevented).toBe(false);
        } finally {
            view.unmount();
        }
    });

    it('detects file payloads via dataTransfer.files or dataTransfer.items even when types is empty', () => {
        const fakeFile = new File(['hello'], 'hello.txt', { type: 'text/plain' });
        const byFiles = new Event('drop') as DragEvent;
        Object.defineProperty(byFiles, 'dataTransfer', { value: { types: [], files: [fakeFile] } });
        expect(isFileOrUriDrag(byFiles)).toBe(true);

        const byItems = new Event('drop') as DragEvent;
        Object.defineProperty(byItems, 'dataTransfer', {
            value: { types: [], files: [], items: [{ kind: 'file' }] },
        });
        expect(isFileOrUriDrag(byItems)).toBe(true);
    });

    it('removes window listeners cleanly on unmount', () => {
        const view = render(<GlobalFileDropGuard />);
        view.unmount();

        const drop = dispatchDragEvent(document.body, 'drop', { types: ['Files'] });
        expect(drop.defaultPrevented).toBe(false);
    });
});
