import React, { useRef, useState, useCallback, useEffect, useMemo } from 'react';
import { Layout, Model, TabNode, TabSetNode, BorderNode, Actions, DockLocation, ITabRenderValues } from 'flexlayout-react';
import TerminalComponent, { TerminalRef } from '../Terminal/Terminal';
import { HighlightRule, TerminalConfig } from '../Terminal/highlightTypes';
import { Theme } from '../appearanceTypes';
import { SessionStatus, normalizeProtocol, PROTOCOL_LABEL } from '../types';
import { TimestampResult } from '../timestampParser';
import { TerminalRuntime } from '../ports';
import { createInitialLayout } from './layoutConfig';
import { confirmDialog } from '../feedback/ConfirmDialog';
import { isFileOrUriDrag } from '../filetransfer/globalFileDropGuard';
import type { TerminalWorkspaceController } from '../../workspace/controller';

const FILE_TRANSFER_TAB_ID = 'file-transfer';
const FLEX_TAB_DRAG_SOURCE_SELECTOR =
    '.flexlayout__tab_button, .flexlayout__border_button, .flexlayout__tabset_header, .flexlayout__tabset_tabbar_outer';

/**
 * 清理 flexlayout-react 0.9.x 残留的静态 DragDropManager.dragState 与分屏遮罩（Issue #84）。
 * 上游库在 clearDragMain() 中漏清静态 dragState，仅在 onDrop 中清空；
 * 当页签拖拽移出窗口取消或未落入 Layout.onDrop 时，dragState 永久残留，
 * 导致后续外部拖入文件也触发分屏预览且遮罩卡死。
 */
function clearFlexLayoutDragState(model: Model): void {
    const layouts = (model as unknown as {
        getLayouts?: () => Map<string, {
            getController?: () => {
                getDragDropManager?: () => {
                    clearDragMain?: () => void;
                    clearDragLocal?: () => void;
                    constructor?: { dragState?: unknown };
                };
            } | undefined;
        }>;
    }).getLayouts?.();
    if (!layouts) return;

    for (const [, layout] of layouts) {
        const ddm = layout?.getController?.()?.getDragDropManager?.();
        if (!ddm) continue;
        if (ddm.constructor && 'dragState' in ddm.constructor) {
            ddm.constructor.dragState = undefined;
        }
        ddm.clearDragMain?.();
        ddm.clearDragLocal?.();
    }
}

export interface TerminalSession {
    id: string;
    connectionId?: string;
    title: string;
    status: SessionStatus;
    config?: any;
    disconnectReason?: string;
}

export interface FlexLayoutAdapterProps {
    onWorkspaceController?: (controller: TerminalWorkspaceController | undefined) => void;
    terminalBadges?: Record<string, string>;
	workspaces?: { id: string; title: string; request: number; restore?: boolean; onClose?(): void; render(): React.ReactNode }[];
	onWorkspaceFocusChange?: (kind: string | null) => void;
    terminals: TerminalSession[];
    onTerminalData: (id: string, data: string) => void;
    terminalRefs: React.MutableRefObject<Map<string, TerminalRef>>;
    onCloseTerminal: (id: string) => void;
    onRenameTerminal: (id: string, newTitle: string) => void;
    onDuplicateTerminal?: (id: string) => void;
    onReconnect?: (id: string) => void;
    activeTerminalId?: string | null;
    onActiveTerminalChange?: (id: string | null) => void;
    isBroadcastMode?: boolean;
    broadcastIds?: string[];
    onToggleTerminalBroadcast?: (id: string) => void;
    onStartBroadcastFrom?: (id: string) => void;
    completionDelay?: number;
    terminalConfig?: TerminalConfig;
    onTerminalFontSizeChange?: (fontSize: number) => void;
    highlightRules?: HighlightRule[];
    theme?: Theme;
    onSelectionParsed?: (result: TimestampResult | null) => void;
    terminalRuntime: TerminalRuntime;
    renderTerminal?: (terminalId: string, attachRef: (value: TerminalRef | null) => void) => React.ReactNode;
    renderFileTransfer?: (activeTerminalId: string | null, terminals: TerminalSession[]) => React.ReactNode;
    onDetachTerminal?: (id: string) => void;
    filePanelRequest?: number;
}

const FlexLayoutAdapter: React.FC<FlexLayoutAdapterProps> = ({
    terminalBadges,
    terminals,
    onTerminalData,
    terminalRefs,
    onCloseTerminal,
    onRenameTerminal,
    onDuplicateTerminal,
    onReconnect,
    activeTerminalId,
    onActiveTerminalChange,
    isBroadcastMode,
    broadcastIds,
    onToggleTerminalBroadcast,
    onStartBroadcastFrom,
    completionDelay,
    terminalConfig,
    onTerminalFontSizeChange,
    highlightRules,
    theme,
    onSelectionParsed,
    terminalRuntime,
    renderTerminal,
    renderFileTransfer,
    onDetachTerminal,
    filePanelRequest,
    workspaces,
    onWorkspaceFocusChange,
    onWorkspaceController,
}) => {
    const [layoutHasContent, setLayoutHasContent] = useState(false);
    const handledWorkspaceRequests = useRef(new Map<string, number>());
    const [contextMenu, setContextMenu] = useState<{ x: number; y: number; id: string } | null>(null);

    // Tab 条拖拽边缘自动滚动（Issue #66）：标签超出一屏时，flexlayout 0.9 的
    // 拖拽不提供边缘滚动，靠边的标签拖不到。库的 Tab 条滚动由
    // .flexlayout__tabset_tabbar_inner（overflowX:auto）的 scrollLeft 承载，
    // 这里在拖拽光标进入其左右边缘带时按距离加速滚动；drop/dragend 时停止。
    const tabStripRef = useRef<HTMLElement | null>(null);
    const tabAutoScrollRafRef = useRef<number | null>(null);
    const lastTabDragPointRef = useRef({ x: 0, y: 0 });
    const isInternalTabDragRef = useRef(false);

    const stopTabAutoScroll = useCallback(() => {
        if (tabAutoScrollRafRef.current !== null) {
            cancelAnimationFrame(tabAutoScrollRafRef.current);
            tabAutoScrollRafRef.current = null;
        }
        tabStripRef.current = null;
    }, []);

    const startTabAutoScroll = useCallback(() => {
        if (tabAutoScrollRafRef.current !== null) return;
        const step = () => {
            const strip = tabStripRef.current;
            if (!strip || !strip.isConnected) {
                tabAutoScrollRafRef.current = null;
                return;
            }
            const rect = strip.getBoundingClientRect();
            const { x } = lastTabDragPointRef.current;
            const edge = 60;
            if (x >= rect.left && x <= rect.left + edge) {
                strip.scrollLeft -= Math.ceil((1 - (x - rect.left) / edge) * 16) + 2;
            } else if (x <= rect.right && x > rect.right - edge) {
                strip.scrollLeft += Math.ceil((1 - (rect.right - x) / edge) * 16) + 2;
            }
            tabAutoScrollRafRef.current = requestAnimationFrame(step);
        };
        tabAutoScrollRafRef.current = requestAnimationFrame(step);
    }, []);

    const handleLayoutDragStartCapture = useCallback((e: React.DragEvent) => {
        const target = e.target as HTMLElement | null;
        if (target?.closest?.(FLEX_TAB_DRAG_SOURCE_SELECTOR)) {
            isInternalTabDragRef.current = true;
        }
    }, []);

    const handleLayoutDragOver = useCallback((e: React.DragEvent) => {
        if (isFileOrUriDrag(e.nativeEvent)) {
            stopTabAutoScroll();
            return;
        }
        const target = e.target as HTMLElement | null;
        const strip = target?.closest?.('.flexlayout__tabset_tabbar_inner') as HTMLElement | null;
        if (strip && strip.scrollWidth > strip.clientWidth) {
            tabStripRef.current = strip;
            lastTabDragPointRef.current = { x: e.clientX, y: e.clientY };
            startTabAutoScroll();
        } else {
            stopTabAutoScroll();
        }
    }, [startTabAutoScroll, stopTabAutoScroll]);

    const handleLayoutDragFinish = useCallback(() => {
        isInternalTabDragRef.current = false;
        stopTabAutoScroll();
    }, [stopTabAutoScroll]);

    // 卸载时兜底停止滚动循环
    useEffect(() => () => stopTabAutoScroll(), [stopTabAutoScroll]);

    // Close context menu on any outside pointer event (including sidebar, other components)
    useEffect(() => {
        if (!contextMenu) return;
        const handler = (e: PointerEvent) => {
            if (e.composedPath().some(node => node instanceof Element && node.hasAttribute('data-tab-context-menu'))) return;
            setContextMenu(null);
        };
        document.addEventListener('pointerdown', handler);
        return () => document.removeEventListener('pointerdown', handler);
    }, [contextMenu]);

    // Fast-lookup map for terminals (updated synchronously, no re-render)
    const terminalsMapRef = useRef(new Map<string, TerminalSession>());
    terminalsMapRef.current = new Map(terminals.map(t => [t.id, t]));

    // Create model once
    const model = useMemo(() => Model.fromJson(createInitialLayout()), []);

    // Issue #84：在 window 捕获阶段兜底清理 flexlayout 残留拖拽态。
    // 1) flexlayout 在 TabButton/BorderButton.onDragEnd 里调用了 stopPropagation()，
    //    且 clearDragMain() 未清静态 dragState，捕获阶段监听 dragend 可绕过之；
    // 2) 外部文件拖入窗口（或非页签拖拽进入）时，若存在上次未落地的残留 dragState，
    //    在 React Layout.onDragEnter 触发前即清空，彻底避免外部文件误触发分屏遮罩。
    useEffect(() => {
        const resetStaleDrag = () => {
            isInternalTabDragRef.current = false;
            stopTabAutoScroll();
            clearFlexLayoutDragState(model);
        };
        const onWindowDragEnd = () => {
            resetStaleDrag();
        };
        const onWindowDragEnter = (e: DragEvent) => {
            if (!isInternalTabDragRef.current || isFileOrUriDrag(e)) {
                resetStaleDrag();
            }
        };
        const onWindowDrop = (e: DragEvent) => {
            if (!isInternalTabDragRef.current || isFileOrUriDrag(e)) {
                resetStaleDrag();
            }
        };
        window.addEventListener('dragend', onWindowDragEnd, true);
        window.addEventListener('dragenter', onWindowDragEnter, true);
        window.addEventListener('drop', onWindowDrop, true);
        return () => {
            window.removeEventListener('dragend', onWindowDragEnd, true);
            window.removeEventListener('dragenter', onWindowDragEnter, true);
            window.removeEventListener('drop', onWindowDrop, true);
            clearFlexLayoutDragState(model);
        };
    }, [model, stopTabAutoScroll]);

    useEffect(() => {
        onWorkspaceController?.({
            selectWorkspace(id) {const node=model.getNodeById(id);if(!(node instanceof TabNode)||node.getComponent()!=='workspace')return false;model.doAction(Actions.selectTab(id));onWorkspaceFocusChange?.(id);return true;},
            presentedWorkspace() {const node=model.getActiveTabset()?.getSelectedNode();return node instanceof TabNode&&node.getComponent()==='workspace'?node.getId():null;},
            selectTerminal(id) {
                const node = model.getNodeById(id);
                if (!(node instanceof TabNode) || node.getComponent() !== 'terminal') return false;
                model.doAction(Actions.selectTab(id));
                onActiveTerminalChange?.(id);
                onWorkspaceFocusChange?.('terminal');
                return true;
            },
            presentedTerminal() {
                const node = model.getActiveTabset()?.getSelectedNode();
                if (!(node instanceof TabNode) || node.getComponent() !== 'terminal') return null;
                return terminalRefs.current.get(node.getId())?.getCursorScreenPosition() ? node.getId() : null;
            },
        });
        return () => onWorkspaceController?.(undefined);
    }, [model, terminalRefs, onWorkspaceController, onActiveTerminalChange, onWorkspaceFocusChange]);

    // Track previous terminal IDs to compute diffs
    const prevTerminalIdsRef = useRef<Set<string>>(new Set());

    const findFirstTabsetId = useCallback((): string | null => {
        let targetId: string | null = null;
        model.visitNodes((node: any) => {
            if (node.getType() === 'tabset' && !targetId) {
                targetId = node.getId();
            }
        });
        return targetId;
    }, [model]);

    const openFileTransferTab = useCallback((terminalId?: string | null) => {
        setLayoutHasContent(true);
        if (terminalId) {
            onActiveTerminalChange?.(terminalId);
        }

        if (model.getNodeById(FILE_TRANSFER_TAB_ID)) {
            model.doAction(Actions.selectTab(FILE_TRANSFER_TAB_ID));
            return;
        }

        const targetId = findFirstTabsetId();
        model.doAction(Actions.addTab(
            {
                type: 'tab',
                id: FILE_TRANSFER_TAB_ID,
                name: '文件传输',
                component: 'fileTransfer',
                enableRename: false,
            },
            targetId || model.getRootRow().getId(),
            DockLocation.CENTER,
            targetId ? -1 : 0,
            true,
        ));
    }, [findFirstTabsetId, model, onActiveTerminalChange]);

    useEffect(() => { if (filePanelRequest) openFileTransferTab(activeTerminalId); }, [filePanelRequest]);

    useEffect(() => {
        for (const workspace of workspaces ?? []) {
            const existing = model.getNodeById(workspace.id);
            const requested = !!workspace.request && workspace.request !== handledWorkspaceRequests.current.get(workspace.id);
            if (!requested && (!workspace.restore || existing)) continue;
            if (requested) handledWorkspaceRequests.current.set(workspace.id, workspace.request);
            if (existing) model.doAction(Actions.selectTab(workspace.id));
            else {
                const target = findFirstTabsetId();
                model.doAction(Actions.addTab({ type: 'tab', id: workspace.id, name: workspace.title, component: 'workspace', enableRename: false }, target || model.getRootRow().getId(), DockLocation.CENTER, -1, requested));
            }
            setLayoutHasContent(true);
            if (requested) onWorkspaceFocusChange?.(workspace.id);
        }
        const existing=new Set((workspaces??[]).map(w=>w.id));
        const remove:string[]=[];model.visitNodes(node=>{if(node instanceof TabNode&&node.getComponent()==='workspace'&&!existing.has(node.getId()))remove.push(node.getId());});
        for(const id of remove){handledWorkspaceRequests.current.delete(id);model.doAction(Actions.deleteTab(id));}
    }, [workspaces, model, findFirstTabsetId, onWorkspaceFocusChange]);

    // --- Sync terminals[] → flexlayout Model ---
    useEffect(() => {
        const currentIds = new Set(terminals.map(t => t.id));
        if (terminals.length) setLayoutHasContent(true);
        const prevIds = prevTerminalIdsRef.current;

        // Add missing terminals. A tab can disappear from the layout model while
        // the session is still present, for example after layout recovery/HMR.
        for (const term of terminals) {
            if (!prevIds.has(term.id) || !model.getNodeById(term.id)) {
                let targetId: string | null = null;

                // Find any existing tabset to add to
                model.visitNodes((node: any) => {
                    if (node.getType() === 'tabset' && !targetId) {
                        targetId = node.getId();
                    }
                });

                // If no tabset exists, add one to root row
                if (!targetId) {
                    const rootRow = model.getRootRow();
                    // Add tab as a new tabset to root — flexlayout auto-creates tabset
                    model.doAction(Actions.addTab(
                        {
                            type: 'tab',
                            id: term.id,
                            name: term.title,
                            component: 'terminal',
                        },
                        rootRow.getId(),
                        DockLocation.CENTER,
                        0,
                        true,
                    ));
                    continue; // skip the normal addTab below; later sessions can use the new tabset
                }

                if (targetId) {
                    model.doAction(Actions.addTab(
                        {
                            type: 'tab',
                            id: term.id,
                            name: term.title,
                            component: 'terminal',
                        },
                        targetId,
                        DockLocation.CENTER,
                        -1,
                        true, // select the new tab
                    ));
                }
            }
        }

        // Remove terminals no longer in state
        for (const prevId of prevIds) {
            if (!currentIds.has(prevId)) {
                try {
                    model.doAction(Actions.deleteTab(prevId));
                } catch {
                    // tab may already be gone
                }
            }
        }

        prevTerminalIdsRef.current = currentIds;
    }, [terminals, model]);

    // 外部上下文（例如 Task 详情）指定终端后，选中已存在的对应 Tab。
    useEffect(() => {
        if (!activeTerminalId || !model.getNodeById(activeTerminalId)) return;
        model.doAction(Actions.selectTab(activeTerminalId));
    }, [activeTerminalId, model]);

    // --- Intercept actions ---
    const handleAction = useCallback((action: any): any => {
        if (action.type === Actions.DELETE_TAB) {
            const tabId = action.data.node;
            const workspace=workspaces?.find(w=>w.id===tabId);if(workspace?.onClose){workspace.onClose();return undefined;}
            if (tabId === FILE_TRANSFER_TAB_ID || (model.getNodeById(tabId) instanceof TabNode && (model.getNodeById(tabId) as TabNode).getComponent() === 'workspace')) {
                return action;
            }
            onCloseTerminal(tabId);
            return undefined; // block flexlayout's own delete; our sync effect handles removal
        }
        if (action.type === Actions.RENAME_TAB) {
            const tabId = action.data.node;
            if (tabId === FILE_TRANSFER_TAB_ID || (model.getNodeById(tabId) instanceof TabNode && (model.getNodeById(tabId) as TabNode).getComponent() === 'workspace')) {
                return undefined;
            }
            const newName = action.data.text;
            if (newName && newName.trim()) {
                onRenameTerminal(tabId, newName.trim());
            }
            return action;
        }
        return action;
    }, [onCloseTerminal, onRenameTerminal, model,workspaces]);

    // --- Factory: render Terminal in each tab ---
    const factory = useCallback((node: TabNode) => {
        if (node.getComponent() === 'workspace') return workspaces?.find(w => w.id === node.getId())?.render() ?? null;
        if (node.getComponent() === 'fileTransfer') {
            return renderFileTransfer?.(activeTerminalId || null, terminals) ?? null;
        }

        const terminalId = node.getId();

        return (
            <TerminalWrapper
                terminalId={terminalId}
                terminalsMapRef={terminalsMapRef}
                onTerminalData={onTerminalData}
                terminalRefs={terminalRefs}
                onActiveTerminalChange={onActiveTerminalChange}
                completionDelay={completionDelay}
                terminalConfig={terminalConfig}
                onTerminalFontSizeChange={onTerminalFontSizeChange}
                highlightRules={highlightRules}
                theme={theme}
                onSelectionParsed={onSelectionParsed}
                terminalRuntime={terminalRuntime}
                renderTerminal={renderTerminal}
                node={node}
                isBroadcastMode={isBroadcastMode}
                broadcastIds={broadcastIds}
                onToggleTerminalBroadcast={onToggleTerminalBroadcast}
            />
        );
    }, [activeTerminalId, terminals, onTerminalData, terminalRefs, completionDelay, terminalConfig, onTerminalFontSizeChange, highlightRules, theme, onSelectionParsed, isBroadcastMode, broadcastIds, onToggleTerminalBroadcast, terminalRuntime, renderTerminal, renderFileTransfer, workspaces]);

    // --- Custom tab rendering ---
    const handleRenderTab = useCallback((node: TabNode, renderValues: ITabRenderValues) => {
        if (node.getComponent() === 'workspace') {if(terminalBadges?.[node.getId()])renderValues.buttons.push(<span key="ai-owner" className="oc-handoff-tab-badge">{terminalBadges[node.getId()]}</span>);return;}
        if (node.getComponent() === 'fileTransfer') {
            renderValues.leading = (
                <span style={{
                    color: 'var(--severity-info)',
                    fontSize: '12px',
                    marginRight: '6px',
                    flexShrink: 0,
                }}>
                    ⇄
                </span>
            );
            renderValues.content = (
                <span style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>
                    文件传输
                </span>
            );
            return;
        }

        const terminalId = node.getId();
        const term = terminalsMapRef.current.get(terminalId);
        if (!term) return;

        const isConnected = term.status === SessionStatus.CONNECTED;

        // Status dot
        renderValues.leading = (
            <span style={{
                display: 'inline-block',
                width: '8px',
                height: '8px',
                borderRadius: '50%',
                backgroundColor: isConnected ? 'var(--success)' : 'var(--severity-danger)',
                marginRight: '6px',
                flexShrink: 0,
            }} />
        );

        // Content: title + broadcast icon + reconnect
        const parts: React.ReactNode[] = [];

        if (isBroadcastMode) {
            const isActive = broadcastIds?.includes(terminalId);
            parts.push(
                <span
                    key="broadcast"
                    style={{
                        cursor: 'pointer',
                        fontSize: '0.85rem',
                        marginRight: '4px',
                    }}
                    onClick={(e) => {
                        e.stopPropagation();
                        onToggleTerminalBroadcast?.(terminalId);
                    }}
                    title={isActive ? '广播已开启' : '广播已关闭'}
                >
                    {isActive ? '📡' : '🔇'}
                </span>
            );
        }

        // 协议 chip:仅非默认协议(telnet)显示,与侧栏会话树风格一致
        // (胶囊形 + 低饱和橙文字 + 冷调深底)。
        if (normalizeProtocol(term.config?.protocol) === 'telnet') {
            parts.push(
                <span
                    key="protocol"
                    style={{
                        display: 'inline-block',
                        marginLeft: '6px',
                        padding: '1px 7px',
                        fontSize: '10px',
                        lineHeight: '1.5',
                        color: 'var(--stage-orange)',
                        backgroundColor: 'var(--bg-primary)',
                        border: '1px solid var(--border)',
                        borderRadius: '999px',
                        flexShrink: 0,
                        userSelect: 'none',
                    }}
                    title="Telnet 协议"
                >
                    {PROTOCOL_LABEL.telnet}
                </span>
            );
        }

        parts.push(
            <span key="title" style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>
                {term.title}
            </span>
        );

        if (terminalBadges?.[terminalId]) {
            parts.push(<span key="ownership" className="oc-handoff-tab-badge">{terminalBadges[terminalId]}</span>);
        }

        if (!isConnected) {
            parts.push(
                <button
                    key="reconnect"
                    style={{
                        backgroundColor: 'var(--success)',
                        color: 'var(--text-on-accent)',
                        border: 'none',
                        padding: '1px 6px',
                        borderRadius: 'var(--radius-xs)',
                        cursor: 'pointer',
                        fontSize: '10px',
                        marginLeft: '6px',
                    }}
                    onClick={(e) => {
                        e.stopPropagation();
                        onReconnect?.(terminalId);
                    }}
                >
                    重连
                </button>
            );
        }

        renderValues.content = <>{parts}</>;

        // Context menu button
        renderValues.buttons.push(
            <div
                key="menu"
                style={{
                    cursor: 'pointer',
                    padding: '0 4px',
                    fontSize: '14px',
                    color: 'var(--text-tertiary)',
                    lineHeight: 1,
                }}
                onClick={(e) => {
                    e.stopPropagation();
                    setContextMenu({ x: e.nativeEvent.clientX, y: e.nativeEvent.clientY, id: terminalId });
                }}
            >
                ···
            </div>
        );

        // Disconnected tab styling
        if (!isConnected) {
            renderValues.leading = (
                <span style={{
                    display: 'inline-block',
                    width: '8px',
                    height: '8px',
                    borderRadius: '50%',
                    backgroundColor: 'var(--severity-danger)',
                    marginRight: '6px',
                    flexShrink: 0,
                }} />
            );
        }
    }, [isBroadcastMode, broadcastIds, onToggleTerminalBroadcast, onReconnect, terminalBadges]);

    // --- Track active terminal ---
    const handleModelChange = useCallback((_model: Model, action: any) => {
        let hasTabs = false;
        _model.visitNodes(n => { if (n.getType() === 'tab') hasTabs = true; });
        setLayoutHasContent(hasTabs);
        const focused = _model.getActiveTabset()?.getSelectedNode() as TabNode | undefined;
        onWorkspaceFocusChange?.(focused ? (focused.getComponent() === 'workspace' ? focused.getId() : focused.getComponent() ?? null) : null);
        const trackActions = [Actions.SELECT_TAB, Actions.SET_ACTIVE_TABSET, Actions.MOVE_NODE, Actions.ADD_TAB];
        if (trackActions.includes(action.type)) {
            let activeId: string | null = null;

            // getActiveTabset() returns the tabset the user last interacted with
            const activeTabset = _model.getActiveTabset();
            if (activeTabset) {
                const selected = activeTabset.getSelectedNode();
                if (selected) {
                    activeId = selected.getId();
                }
            }

            // Fallback: scan all tabsets (needed for MOVE_NODE / ADD_TAB
            // where getActiveTabset may not be updated yet)
            if (!activeId) {
                _model.visitNodes((node: any) => {
                    if (node.getType() === 'tabset') {
                        const selected = node.getSelectedNode();
                        if (selected) {
                            activeId = selected.getId();
                        }
                    }
                });
            }

            if (activeId && terminalsMapRef.current.has(activeId)) {
                onActiveTerminalChange?.(activeId);
            } else if (!activeId) {
                onActiveTerminalChange?.(null);
            }
        }

        // Fit only visible (selected) terminals after layout changes
        setTimeout(() => {
            _model.visitNodes((node: any) => {
                if (node.getType() === 'tabset') {
                    const selected = node.getSelectedNode();
                    if (selected) {
                        const ref = terminalRefs.current.get(selected.getId());
                        try { ref?.fit(); } catch { /* ignore */ }
                    }
                }
            });
        }, 100);
    }, [onActiveTerminalChange, terminalRefs, onWorkspaceFocusChange]);

    // --- Context menu handler from right-click on tabs ---
    const handleContextMenu = useCallback((node: TabNode | TabSetNode | BorderNode, event: React.MouseEvent<HTMLElement>) => {
        if (node instanceof TabNode && node.getComponent() === 'terminal') {
            event.preventDefault();
            setContextMenu({ x: event.clientX, y: event.clientY, id: node.getId() });
        }
    }, []);

    return (
        <div
            style={{ height: '100%', position: 'relative', overflow: 'hidden' }}
            onDragStartCapture={handleLayoutDragStartCapture}
            onDragOver={handleLayoutDragOver}
            onDrop={handleLayoutDragFinish}
            onDragEnd={handleLayoutDragFinish}
            onPointerDown={(e) => {
                if (e.nativeEvent.composedPath().some(node => node instanceof Element && node.hasAttribute('data-tab-context-menu'))) return;
                setContextMenu(null);
            }}
        >
            {!layoutHasContent && terminals.length === 0 ? (
                <div style={{
                    height: '100%',
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'center',
                    color: 'var(--text-muted)',
                }}>
                    暂无活动连接。请点击“新建连接”开始使用。
                </div>
            ) : (
                <Layout
                    model={model}
                    factory={factory}
                    onAction={handleAction}
                    onRenderTab={handleRenderTab}
                    onModelChange={handleModelChange}
                    onContextMenu={handleContextMenu}
                    realtimeResize={true}
                />
            )}

            {/* Context Menu */}
            {contextMenu && (
                <ContextMenu
                    x={contextMenu.x}
                    y={contextMenu.y}
                    terminalId={contextMenu.id}
                    terminals={terminals}
                    onCloseTerminal={(id) => { onCloseTerminal(id); setContextMenu(null); }}
                    onRename={(id, name) => { onRenameTerminal(id, name); setContextMenu(null); }}
                    onDuplicate={onDuplicateTerminal ? (id) => { onDuplicateTerminal(id); setContextMenu(null); } : undefined}
                    onOpenFileTransfer={renderFileTransfer ? (id) => { openFileTransferTab(id); setContextMenu(null); } : undefined}
                    onDetach={onDetachTerminal ? (id) => { onDetachTerminal(id); setContextMenu(null); } : undefined}
                    isBroadcastMode={isBroadcastMode}
                    broadcastIds={broadcastIds}
                    onToggleTerminalBroadcast={onToggleTerminalBroadcast ? (id) => { onToggleTerminalBroadcast(id); setContextMenu(null); } : undefined}
                    onStartBroadcastFrom={onStartBroadcastFrom ? (id) => { onStartBroadcastFrom(id); setContextMenu(null); } : undefined}
                    onClose={() => setContextMenu(null)}
                />
            )}
        </div>
    );
};

// --- Terminal wrapper with resize listener ---
interface TerminalWrapperProps {
    terminalId: string;
    terminalsMapRef: React.MutableRefObject<Map<string, TerminalSession>>;
    onTerminalData: (id: string, data: string) => void;
    terminalRefs: React.MutableRefObject<Map<string, TerminalRef>>;
    onActiveTerminalChange?: (id: string | null) => void;
    completionDelay?: number;
    terminalConfig?: TerminalConfig;
    onTerminalFontSizeChange?: (fontSize: number) => void;
    highlightRules?: HighlightRule[];
    theme?: Theme;
    onSelectionParsed?: (result: TimestampResult | null) => void;
    node: TabNode;
    isBroadcastMode?: boolean;
    broadcastIds?: string[];
    onToggleTerminalBroadcast?: (id: string) => void;
    terminalRuntime: TerminalRuntime;
    renderTerminal?: (terminalId: string, attachRef: (value: TerminalRef | null) => void) => React.ReactNode;
}

const TerminalWrapper: React.FC<TerminalWrapperProps> = ({
    terminalId,
    onTerminalData,
    terminalRefs,
    onActiveTerminalChange,
    completionDelay,
    terminalConfig,
    onTerminalFontSizeChange,
    highlightRules,
    theme,
    onSelectionParsed,
    node,
    isBroadcastMode,
    broadcastIds,
    onToggleTerminalBroadcast,
    terminalRuntime,
    renderTerminal,
}) => {
    // Register resize listener on the tab node
    useEffect(() => {
        node.setEventListener('resize', () => {
            setTimeout(() => {
                const ref = terminalRefs.current.get(terminalId);
                try { ref?.fit(); } catch { /* ignore */ }
            }, 50);
        });
        return () => node.removeEventListener('resize');
    }, [node, terminalId, terminalRefs]);

    // Focus terminal when this tab becomes visible
    useEffect(() => {
        node.setEventListener('visibility', (event: { visible: boolean }) => {
            if (!event.visible) return;
            setTimeout(() => {
                const ref = terminalRefs.current.get(terminalId);
                try { ref?.fit(); ref?.focus(); } catch { /* ignore */ }
            }, 50);
        });
        return () => node.removeEventListener('visibility');
    }, [node, terminalId, terminalRefs]);

    const isActive = broadcastIds?.includes(terminalId);
    const attachRef = useCallback((value: TerminalRef | null) => {
        if (value) terminalRefs.current.set(terminalId, value);
        else terminalRefs.current.delete(terminalId);
    }, [terminalId, terminalRefs]);

    return (
        <div
            style={{ height: '100%', width: '100%', minWidth: 0, minHeight: 0, position: 'relative', overflow: 'hidden' }}
            onPointerDownCapture={() => onActiveTerminalChange?.(terminalId)}
            onFocusCapture={() => onActiveTerminalChange?.(terminalId)}
        >
            {renderTerminal ? renderTerminal(terminalId, attachRef) : (
                <TerminalComponent
                    id={terminalId}
                    sessionID={terminalId}
                    onData={(data) => onTerminalData(terminalId, data)}
                    completionDelay={completionDelay}
                    terminalConfig={terminalConfig}
                    onFontSizeChange={onTerminalFontSizeChange}
                    highlightRules={highlightRules}
                    theme={theme}
                    onSelectionParsed={onSelectionParsed}
                    runtime={terminalRuntime}
                    ref={attachRef}
                />
            )}
            {/* Broadcast overlay */}
            {isBroadcastMode && (
                <div
                    style={{
                        position: 'absolute',
                        top: '10px',
                        right: '20px',
                        zIndex: 10,
                        backgroundColor: isActive ? 'color-mix(in srgb, var(--success) 90%, transparent)' : 'var(--bg-hover)',
                        color: 'var(--text-on-accent)',
                        padding: '4px 8px',
                        borderRadius: 'var(--radius-sm)',
                        fontSize: '12px',
                        cursor: 'pointer',
                        display: 'flex',
                        alignItems: 'center',
                        gap: '4px',
                        boxShadow: '0 2px 4px var(--shadow)',
                        border: isActive ? '1px solid var(--success)' : '1px solid var(--border-strong)',
                        userSelect: 'none',
                    }}
                    onClick={(e) => {
                        e.stopPropagation();
                        onToggleTerminalBroadcast?.(terminalId);
                    }}
                    title={isActive ? '点击退出广播组' : '点击加入广播组'}
                >
                    {isActive ? '📡 广播中' : '🔇 已静音'}
                </div>
            )}
        </div>
    );
};

// --- Context Menu ---
interface ContextMenuProps {
    x: number;
    y: number;
    terminalId: string;
    terminals: TerminalSession[];
    onCloseTerminal: (id: string) => void;
    onRename: (id: string, name: string) => void;
    onDuplicate?: (id: string) => void;
    onOpenFileTransfer?: (id: string) => void;
    onDetach?: (id: string) => void;
    isBroadcastMode?: boolean;
    broadcastIds?: string[];
    onToggleTerminalBroadcast?: (id: string) => void;
    onStartBroadcastFrom?: (id: string) => void;
    onClose: () => void;
}

const ContextMenu: React.FC<ContextMenuProps> = ({ x, y, terminalId, terminals, onCloseTerminal, onRename, onDuplicate, onOpenFileTransfer, onDetach, isBroadcastMode, broadcastIds, onToggleTerminalBroadcast, onStartBroadcastFrom, onClose }) => {
    const term = terminals.find(t => t.id === terminalId);
    const idx = terminals.findIndex(t => t.id === terminalId);

    // 广播菜单项文案与行为随状态变化:
    //   未开启        → 开启广播(仅本标签)
    //   已开 + 在组内  → 退出广播组
    //   已开 + 不在组  → 加入广播组
    // 断开的终端置灰,不可操作。
    const broadcastProps = useMemo(() => {
        if (!onStartBroadcastFrom && !onToggleTerminalBroadcast) return null;
        const isConnected = term?.status === SessionStatus.CONNECTED;
        const inGroup = isBroadcastMode && (broadcastIds?.includes(terminalId) ?? false);
        let label: string;
        let onClick: (() => void) | null;
        if (!isBroadcastMode) {
            label = '📡 开启广播(仅本标签)';
            onClick = onStartBroadcastFrom ? () => onStartBroadcastFrom(terminalId) : null;
        } else if (inGroup) {
            label = '🔇 退出广播组';
            onClick = onToggleTerminalBroadcast ? () => onToggleTerminalBroadcast(terminalId) : null;
        } else {
            label = '📡 加入广播组';
            onClick = onToggleTerminalBroadcast ? () => onToggleTerminalBroadcast(terminalId) : null;
        }
        const disabled = !isConnected || !onClick;
        return { label, onClick: disabled ? null : onClick, disabled };
    }, [term, isBroadcastMode, broadcastIds, terminalId, onStartBroadcastFrom, onToggleTerminalBroadcast]);

    return (
        <div
            data-tab-context-menu
            style={{
                position: 'fixed',
                top: y,
                left: x,
                backgroundColor: 'var(--bg-secondary)',
                border: '1px solid var(--border)',
                boxShadow: '0 2px 8px var(--shadow)',
                borderRadius: 'var(--radius-sm)',
                zIndex: 2000,
                minWidth: '140px',
                padding: '4px 0',
            }}
            onClick={(e) => e.stopPropagation()}
        >
            <div style={menuItemStyle} onClick={() => {
                const currentTitle = term?.title || '';
                onClose();
                void confirmDialog.prompt({
                    title: '重命名标签',
                    fields: [{ key: 'name', label: '标签名称', defaultValue: currentTitle, placeholder: '输入新名称', required: true }],
                    confirmText: '重命名',
                }).then((values) => {
                    const next = values?.name?.trim();
                    if (next) onRename(terminalId, next);
                });
            }}>
                重命名
            </div>
            {onDuplicate && (
                <div style={menuItemStyle} onClick={() => { onDuplicate(terminalId); onClose(); }}>
                    复制标签
                </div>
            )}
            {onDetach && (
                <div style={menuItemStyle} onClick={() => { onDetach(terminalId); onClose(); }}>
                    独立窗口打开
                </div>
            )}
            {broadcastProps && (
                <div
                    style={{
                        ...menuItemStyle,
                        color: broadcastProps.disabled ? 'var(--text-disabled)' : 'var(--text-secondary)',
                        cursor: broadcastProps.disabled ? 'default' : 'pointer',
                    }}
                    onClick={() => {
                        if (broadcastProps.disabled || !broadcastProps.onClick) return;
                        broadcastProps.onClick();
                        onClose();
                    }}
                >
                    {broadcastProps.label}
                </div>
            )}
            <div style={menuSeparatorStyle} />
            <div style={menuItemStyle} onClick={() => { onCloseTerminal(terminalId); onClose(); }}>
                关闭
            </div>
            <div style={{
                ...menuItemStyle,
                color: terminals.length <= 1 ? 'var(--text-disabled)' : 'var(--text-secondary)',
                cursor: terminals.length <= 1 ? 'default' : 'pointer',
            }} onClick={() => {
                if (terminals.length > 1) {
                    terminals.forEach(t => {
                        if (t.id !== terminalId) onCloseTerminal(t.id);
                    });
                }
                onClose();
            }}>
                关闭其他
            </div>
            <div style={{
                ...menuItemStyle,
                color: idx >= 0 && idx < terminals.length - 1 ? 'var(--text-secondary)' : 'var(--text-disabled)',
                cursor: idx >= 0 && idx < terminals.length - 1 ? 'pointer' : 'default',
            }} onClick={() => {
                if (idx >= 0 && idx < terminals.length - 1) {
                    terminals.slice(idx + 1).forEach(t => onCloseTerminal(t.id));
                }
                onClose();
            }}>
                关闭右侧全部
            </div>
            <div style={menuSeparatorStyle} />
            {onOpenFileTransfer && (
                <div style={menuItemStyle} onClick={() => {
                    onOpenFileTransfer(terminalId);
                    onClose();
                }}>
                    文件传输
                </div>
            )}
        </div>
    );
};

const menuItemStyle: React.CSSProperties = {
    padding: '6px 12px',
    cursor: 'pointer',
    fontSize: '13px',
    color: 'var(--text-secondary)',
};

const menuSeparatorStyle: React.CSSProperties = {
    height: '1px',
    backgroundColor: 'var(--border)',
    margin: '4px 0',
};

export default FlexLayoutAdapter;
