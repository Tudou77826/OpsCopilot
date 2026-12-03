import React, { useState, useEffect } from 'react';
import { QuickCommand } from '../ports';
import { confirmDialog } from '../feedback/ConfirmDialog';
import './CommandGrid.css';

export type CommandGridDensity = 'compact' | 'comfortable' | 'spacious';

const DENSITY_STORAGE_KEY = 'opscopilot-quickcmd-density';
const DENSITY_ORDER: CommandGridDensity[] = ['compact', 'comfortable', 'spacious'];
const DENSITY_LABEL: Record<CommandGridDensity, string> = {
    compact: '紧凑',
    comfortable: '标准',
    spacious: '宽松',
};

function readStoredDensity(): CommandGridDensity {
    try {
        const v = localStorage.getItem(DENSITY_STORAGE_KEY);
        if (v === 'compact' || v === 'comfortable' || v === 'spacious') return v;
    } catch { /* ignore */ }
    return 'comfortable';
}

interface CommandGridProps {
    commands: QuickCommand[];
    onExecute: (content: string, commandId?: string, useVariables?: boolean) => void;
    onEdit: (command: QuickCommand) => void;
    onDelete: (id: string) => void;
    onAdd: () => void;
    /** 传入时在顶部工具栏显示「导入」按钮。宿主未提供导入能力时不传（入口自动消失）。 */
    onImport?: () => void;
    /** 广播执行：右键菜单出现「发送广播」项。宿主未提供广播能力时不传（菜单项自动消失）。 */
    onBroadcast?: (content: string, commandId?: string) => void;
    /** 当前搜索关键字（在当前分组内进一步过滤） */
    searchQuery: string;
    onSearchChange: (query: string) => void;
    /** 拖拽排序回调：给出当前分组命令的新顺序（搜索过滤时不允许拖拽） */
    onReorder: (ordered: QuickCommand[]) => void;
}

const CommandGrid: React.FC<CommandGridProps> = ({
    commands,
    onExecute,
    onEdit,
    onDelete,
    onAdd,
    onImport,
    onBroadcast,
    searchQuery,
    onSearchChange,
    onReorder,
}) => {
    const [contextMenu, setContextMenu] = useState<{ x: number; y: number; cmdId: string } | null>(null);
    const [density, setDensity] = useState<CommandGridDensity>(readStoredDensity);
    const searchInputRef = React.useRef<HTMLInputElement>(null);

    const trimmedQuery = searchQuery.trim();

    const cycleDensity = () => {
        const next = DENSITY_ORDER[(DENSITY_ORDER.indexOf(density) + 1) % DENSITY_ORDER.length];
        setDensity(next);
        try { localStorage.setItem(DENSITY_STORAGE_KEY, next); } catch { /* ignore */ }
    };

    // 拖拽排序：搜索过滤时顺序意义不明确，禁用；只有一张卡时无意义，也禁用
    const canReorder = commands.length > 1 && !trimmedQuery;
    const [dragId, setDragId] = useState<string | null>(null);
    const [dropHint, setDropHint] = useState<{ id: string; before: boolean } | null>(null);

    const commitReorder = (hint: { id: string; before: boolean }) => {
        if (!dragId || dragId === hint.id) return;
        const dragged = commands.find(c => c.id === dragId);
        if (!dragged) return;
        const rest = commands.filter(c => c.id !== dragId);
        const targetIdx = rest.findIndex(c => c.id === hint.id);
        if (targetIdx < 0) return;
        rest.splice(hint.before ? targetIdx : targetIdx + 1, 0, dragged);
        onReorder(rest);
    };

    // Close context menu on any outside pointer event (including xterm.js terminals)
    useEffect(() => {
        if (!contextMenu) return;
        const handler = (e: PointerEvent) => {
            if (e.composedPath().some(node => node instanceof Element && node.getAttribute('data-testid') === 'command-context-menu')) return;
            setContextMenu(null);
        };
        document.addEventListener('pointerdown', handler);
        return () => document.removeEventListener('pointerdown', handler);
    }, [contextMenu]);

    return (
        <>
            <div className="oc-quickcmd-main">
                {/* 顶部紧凑工具栏：搜索 / 条数 / 导入 / 添加，固定不随命令列表滚走 */}
                <div className="oc-quickcmd-toolbar">
                    <div
                        className="oc-quickcmd-search"
                        data-testid="command-search"
                        onClick={(e) => {
                            e.stopPropagation();
                            searchInputRef.current?.focus();
                        }}
                    >
                        <span className="oc-quickcmd-search-icon" aria-hidden>
                            <svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round">
                                <circle cx="7" cy="7" r="4.8" />
                                <line x1="10.6" y1="10.6" x2="14" y2="14" />
                            </svg>
                        </span>
                        <input
                            ref={searchInputRef}
                            className="oc-quickcmd-search-input"
                            value={searchQuery}
                            onChange={(e) => onSearchChange(e.target.value)}
                            placeholder="筛选命令..."
                            aria-label="搜索快捷命令"
                            onClick={(e) => e.stopPropagation()}
                        />
                        {searchQuery && (
                            <button
                                type="button"
                                className="oc-quickcmd-search-clear"
                                aria-label="清空搜索"
                                title="清空搜索"
                                onClick={(e) => {
                                    e.stopPropagation();
                                    onSearchChange('');
                                    searchInputRef.current?.focus();
                                }}
                            >
                                ×
                            </button>
                        )}
                    </div>

                    <div className="oc-quickcmd-actions">
                        <button
                            type="button"
                            className="oc-quickcmd-tool-btn"
                            onClick={cycleDensity}
                            title={`当前密度：${DENSITY_LABEL[density]}（点击切换：紧凑 / 标准 / 宽松）`}
                            aria-label={`切换显示密度，当前${DENSITY_LABEL[density]}`}
                            data-testid="command-density-btn"
                        >
                            <svg width="11" height="11" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" aria-hidden>
                                <rect x="2" y="2.5" width="4.5" height="4.5" rx="1" />
                                <rect x="9.5" y="2.5" width="4.5" height="4.5" rx="1" />
                                <rect x="2" y="9" width="4.5" height="4.5" rx="1" />
                                <rect x="9.5" y="9" width="4.5" height="4.5" rx="1" />
                            </svg>
                            <span>{DENSITY_LABEL[density]}</span>
                        </button>
                        {onImport && (
                            <button
                                type="button"
                                className="oc-quickcmd-tool-btn"
                                onClick={onImport}
                                title="从本机 Xshell 导入快捷命令"
                                data-testid="command-import-btn"
                            >
                                导入
                            </button>
                        )}
                        <button
                            type="button"
                            className="oc-quickcmd-tool-btn oc-quickcmd-tool-btn--add"
                            onClick={onAdd}
                            data-testid="command-add-btn"
                        >
                            + 添加
                        </button>
                    </div>
                </div>

                {/* 命令网格区：等宽自适应列对齐，长列表在内部平滑滚动 */}
                <div className="oc-quickcmd-grid-scroll" data-testid="command-grid" data-density={density}>
                    {commands.length > 0 ? (
                        <div className={`oc-quickcmd-grid${density !== 'comfortable' ? ` oc-quickcmd-grid--${density}` : ''}`}>
                            {commands.map(cmd => {
                                const isDragging = dragId === cmd.id;
                                const isDropTarget = dropHint?.id === cmd.id;
                                const cardClass = [
                                    'oc-quickcmd-card',
                                    isDragging ? 'oc-quickcmd-card--dragging' : '',
                                    isDropTarget
                                        ? (dropHint!.before ? 'oc-quickcmd-card--drop-before' : 'oc-quickcmd-card--drop-after')
                                        : '',
                                ].filter(Boolean).join(' ');

                                return (
                                    <div
                                        key={cmd.id}
                                        className={cardClass}
                                        draggable={canReorder}
                                        onDragStart={(e) => {
                                            setDragId(cmd.id);
                                            e.dataTransfer.effectAllowed = 'move';
                                            // WebView2 要求 dataTransfer 有数据才允许 drop
                                            e.dataTransfer.setData('text/plain', cmd.id);
                                        }}
                                        onDragEnd={() => { setDragId(null); setDropHint(null); }}
                                        onDragOver={(e) => {
                                            if (!dragId || dragId === cmd.id) return;
                                            e.preventDefault();
                                            e.dataTransfer.dropEffect = 'move';
                                            const rect = e.currentTarget.getBoundingClientRect();
                                            setDropHint({ id: cmd.id, before: e.clientX - rect.left < rect.width / 2 });
                                        }}
                                        onDragLeave={() => {
                                            if (dropHint?.id === cmd.id) setDropHint(null);
                                        }}
                                        onDrop={(e) => {
                                            e.preventDefault();
                                            if (dropHint?.id === cmd.id) commitReorder(dropHint);
                                            setDragId(null);
                                            setDropHint(null);
                                        }}
                                        onClick={() => cmd.useVariables ? onExecute(cmd.content, cmd.id, true) : onExecute(cmd.content, cmd.id)}
                                        onContextMenu={(e) => {
                                            e.preventDefault();
                                            setContextMenu({ x: e.clientX, y: e.clientY, cmdId: cmd.id });
                                        }}
                                        title={cmd.content}
                                        data-testid={`command-card-${cmd.id}`}
                                    >
                                        <span className="oc-quickcmd-card-icon" aria-hidden>
                                            <svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round">
                                                <polyline points="3 4.5 7 8 3 11.5" />
                                                <line x1="8.5" y1="11.5" x2="13" y2="11.5" />
                                            </svg>
                                        </span>
                                        <span className="oc-quickcmd-card-name">{cmd.name}</span>
                                        {cmd.useVariables && (
                                            <span className="oc-quickcmd-card-var" title="含变量模板" aria-hidden>
                                                {'{}'}
                                            </span>
                                        )}
                                    </div>
                                );
                            })}
                        </div>
                    ) : (
                        <div className="oc-quickcmd-empty">
                            {trimmedQuery ? (
                                <>
                                    <span>未找到匹配「{trimmedQuery}」的命令</span>
                                    <button
                                        type="button"
                                        className="oc-quickcmd-empty-btn"
                                        onClick={() => onSearchChange('')}
                                    >
                                        清空筛选
                                    </button>
                                </>
                            ) : (
                                <>
                                    <span>当前分组暂无快捷命令</span>
                                    <button
                                        type="button"
                                        className="oc-quickcmd-empty-btn"
                                        onClick={onAdd}
                                    >
                                        + 添加一条
                                    </button>
                                </>
                            )}
                        </div>
                    )}
                </div>
            </div>

            {contextMenu && (
                <>
                    <div className="oc-quickcmd-backdrop" onClick={() => setContextMenu(null)} />
                    {(() => {
                        // 边界感知定位：菜单出现在指针处，但整体限制在视口内，
                        // 靠近屏幕底部/右缘时向上/向左收，避免弹出可视区外。
                        const MENU_W = 104;
                        const command = commands.find(cmd => cmd.id === contextMenu.cmdId);
                        const broadcast = command && !command.useVariables ? onBroadcast : undefined;
                        const MENU_H = broadcast ? 100 : 70;
                        const top = Math.max(8, Math.min(contextMenu.y, window.innerHeight - MENU_H - 8));
                        const left = Math.max(8, Math.min(contextMenu.x, window.innerWidth - MENU_W - 8));
                        return (
                            <div className="oc-quickcmd-menu" style={{ top, left }} data-testid="command-context-menu">
                                {broadcast && (
                                    <div
                                        className="oc-quickcmd-menu-item"
                                        onClick={() => {
                                            const cmd = commands.find(c => c.id === contextMenu.cmdId);
                                            if (cmd) broadcast(cmd.content, cmd.id);
                                            setContextMenu(null);
                                        }}
                                    >
                                        发送广播
                                    </div>
                                )}
                                <div
                                    className="oc-quickcmd-menu-item"
                                    onClick={() => {
                                        const cmd = commands.find(c => c.id === contextMenu.cmdId);
                                        if (cmd) onEdit(cmd);
                                        setContextMenu(null);
                                    }}
                                >
                                    编辑
                                </div>
                                <div
                                    className="oc-quickcmd-menu-item oc-quickcmd-menu-item--danger"
                                    onClick={async () => {
                                        const cmd = commands.find(c => c.id === contextMenu.cmdId);
                                        setContextMenu(null);
                                        if (!cmd) return;
                                        const ok = await confirmDialog.show({
                                            title: '删除快捷命令',
                                            message: `确定删除「${cmd.name}」？此操作立即生效且不可恢复。`,
                                            confirmText: '删除',
                                            danger: true,
                                        });
                                        if (ok) onDelete(cmd.id);
                                    }}
                                >
                                    删除
                                </div>
                            </div>
                        );
                    })()}
                </>
            )}
        </>
    );
};

export default CommandGrid;
