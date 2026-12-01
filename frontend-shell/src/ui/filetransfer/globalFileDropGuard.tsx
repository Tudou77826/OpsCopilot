import React, { useEffect } from 'react';

const FILE_OR_URI_DRAG_TYPES = new Set([
    'Files',
    'text/uri-list',
    'application/x-moz-file',
    'application/x-opscopilot-local-file',
]);

/**
 * 判断拖拽事件是否携带外部文件、URI 或 OpsCopilot 本地文件列表项。
 * 故意不拦截纯 text/plain（例如 FlexLayout 页签拖拽、会话树拖拽、快捷命令排序）。
 */
export function isFileOrUriDrag(event: DragEvent): boolean {
    const dt = event.dataTransfer;
    if (!dt) return false;

    const types = dt.types ? Array.from(dt.types) : [];
    if (types.some((t) => FILE_OR_URI_DRAG_TYPES.has(t))) {
        return true;
    }

    if (dt.files && dt.files.length > 0) {
        return true;
    }

    if (dt.items && dt.items.length > 0) {
        for (let i = 0; i < dt.items.length; i++) {
            if (dt.items[i]?.kind === 'file') {
                return true;
            }
        }
    }

    return false;
}

/**
 * 应用级全局文件拖放守卫（Issue #84）：
 * 在捕获阶段对文件/URI 拖拽调用 preventDefault()，彻底阻断 WebView2/Chromium
 * 的默认导航打开或文件下载（下发）动作，无论当前是否打开了 FilesPanel。
 *
 * 刻意不调用 stopPropagation()：
 * 1. 允许多个 FilesPanel 实例各自的 pane handler 正常接收事件；
 * 2. 允许 Wails OnFileDrop 正常感知拖放坐标与真实路径。
 */
export function installGlobalFileDropGuard(target: EventTarget = window): () => void {
    const onDragOver = (event: Event) => {
        const dragEvent = event as DragEvent;
        if (isFileOrUriDrag(dragEvent)) {
            dragEvent.preventDefault();
        }
    };

    const onDrop = (event: Event) => {
        const dragEvent = event as DragEvent;
        if (isFileOrUriDrag(dragEvent)) {
            dragEvent.preventDefault();
        }
    };

    target.addEventListener('dragover', onDragOver, true);
    target.addEventListener('drop', onDrop, true);

    return () => {
        target.removeEventListener('dragover', onDragOver, true);
        target.removeEventListener('drop', onDrop, true);
    };
}

/**
 * 桌面端与壳端根入口必须挂载的全局文件拖放守卫组件。
 */
export const GlobalFileDropGuard: React.FC = () => {
    useEffect(() => installGlobalFileDropGuard(window), []);
    return null;
};

export default GlobalFileDropGuard;
