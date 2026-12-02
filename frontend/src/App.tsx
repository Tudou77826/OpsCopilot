import { lazy, Suspense, useState, useRef, useEffect, useCallback, useMemo } from 'react';
import { TbClock, TbScreenShare, TbStethoscope, TbMessageChatbot, TbCode, TbBolt, TbBook } from 'react-icons/tb';
import { useToast } from './components/Toast/Toast';
import { confirmDialog } from './components/ConfirmDialog/ConfirmDialog';
import './App.css';
import { ProductFrame, ProductToolbar, ProductNavigation } from '../../frontend-shell/src/ui/product/ProductChrome';
import { TerminalRef } from './components/Terminal/Terminal';
import FlexLayoutAdapter from './components/FlexLayout/FlexLayoutAdapter';
import type { AssistantPageOption } from '../../frontend-shell/src/assistant/runtime';
import { useTerminalReconnect } from './components/TerminalHandoff/useTerminalReconnect';
import QuickCommandPanel from './components/QuickCommandPanel/QuickCommandPanel';
import BottomBar from './components/BottomBar/BottomBar';
import { StartupConsent } from './components/ServiceCenter/ServiceCenter';
import { CountServiceUsage, DispatchQuickCommandTemplate, WorkspaceDiscard } from '../wailsjs/go/main/App';
import SmartConnectModal from './components/SmartConnectModal/SmartConnectModal';
import Sidebar from './components/Sidebar/Sidebar';
import SettingsModal from './components/SettingsModal/SettingsModal';
import { wailsCompanionHost } from './shell-adapter/wailsCompanionHost';
import { wailsSocialHost } from './shell-adapter/wailsSocialHost';
import { FloatingCompanion } from '../../frontend-shell/src/ui/companion/FloatingCompanion';
import { emitCompanionSignal } from '../../frontend-shell/src/companion/signals';
import ConfirmCloseModal from './components/ConfirmCloseModal/ConfirmCloseModal';
import CommandQueryOverlay from './components/CommandQueryOverlay/CommandQueryOverlay';
import { useCommandQuery } from '../../frontend-shell/src/ui/product/useCommandQuery';
import { useProductNavigation } from '../../frontend-shell/src/ui/product/useProductNavigation';
import { generateWailsCommand } from './shell-adapter/wailsCommandQuery';
import ConnectErrorModal from './components/ConnectErrorModal/ConnectErrorModal';
import { ConnectionConfig, SessionStatus, SessionDisconnectedEvent } from './types';
import { HighlightRule, TerminalConfig } from './components/Terminal/highlightTypes';
import { assessPattern } from './components/Terminal/highlight/regexSafety';
import { normalizeTerminalConfig } from './components/Terminal/terminalAppearance';
import { Theme } from './components/appearanceTypes';
import { DEFAULT_THEME, normalizeTheme, persistTheme, readPersistedTheme } from './components/appearance';
import type { Skin } from '../../frontend-shell/src/ui/appearanceTypes';
import { applySkin, persistSkin, readPersistedSkinChoice } from '../../frontend-shell/src/ui/appearance';
import { TimestampResult } from './utils/timestampParser';
import { writeTerminalModeReset } from './terminalModeReset';
import { flushTerminalInitialOutput } from './terminalOutputFlush';
import { shouldKeepTerminalDataLocal } from '../../frontend-shell/src/ui/Terminal/statusReplies';
import { KnowledgeTarget } from './components/AI';
import type { main } from '../wailsjs/go/models';
import { wailsDatabaseRuntime } from './shell-adapter/wailsDatabaseRuntime';
import { AssistantFileWorkspaceView, useAssistantFileWorkspaces } from './components/Sidebar/AssistantFileWorkspace';
import { FileWorkspaceDismiss, FileWorkspaceTakeover } from '../wailsjs/go/main/App';
import { useAssistantDatabaseWorkspaces } from './components/Sidebar/useAssistantDatabaseWorkspaces';
import { AssistantDatabaseWorkspaceView } from './components/Sidebar/AssistantDatabaseWorkspace';
import { DatabaseWorkspaceDismiss, DatabaseWorkspaceTakeover } from '../wailsjs/go/main/App';
import { useWorkspaceBridge } from './components/Sidebar/useWorkspaceBridge';
import type { TerminalWorkspaceController, WorkspaceTab } from '../../frontend-shell/src/workspace/controller';

const DatabaseWorkspace = lazy(() => import('../../frontend-shell/src/ui/database/DatabaseWorkspace').then(module => ({ default: module.DatabaseWorkspace })));

interface TerminalSession {
    id: string;
    connectionId?: string;
    title: string;
    status: SessionStatus;
    config?: ConnectionConfig;
    disconnectReason?: string;
}

const DAILY_UPDATE_CHECK_HOUR = 8;
const ATTENTION_DOT_COLOR = 'var(--danger)';

const getDelayUntilNextDailyUpdateCheck = (now = new Date()) => {
    const next = new Date(now);
    next.setHours(DAILY_UPDATE_CHECK_HOUR, 0, 0, 0);
    if (next.getTime() <= now.getTime()) {
        next.setDate(next.getDate() + 1);
    }
    return next.getTime() - now.getTime();
};

function App() {
    const [databaseRequest, setDatabaseRequest] = useState(0);
    const [workspaceKind, setWorkspaceKind] = useState<string | null>('terminal');
    const workspaceKindRef = useRef(workspaceKind); workspaceKindRef.current = workspaceKind;
    const [settingsInitialTab, setSettingsInitialTab] = useState<'llm' | 'servicecenter' | 'achievements' | 'experimental'>('llm');
    const [companionEnabled, setCompanionEnabled] = useState(false);
    const [companionDocked, setCompanionDocked] = useState<boolean>(() => {
        try { return localStorage.getItem('opscopilot.companion.docked.v1') === 'true'; } catch { return false; }
    });
    useEffect(() => {
        try { localStorage.setItem('opscopilot.companion.docked.v1', String(companionDocked)); } catch { /* ignore */ }
    }, [companionDocked]);
    const prevTerminalStatusRef = useRef<Map<string, SessionStatus>>(new Map());
    const toast = useToast();
    const [status, setStatus] = useState("就绪");
    const [isSmartModalOpen, setIsSmartModalOpen] = useState(false);
    const { settingsOpen:isSettingsOpen, setSettingsOpen:setIsSettingsOpen, sidebarOpen:isSidebarOpen, setSidebarOpen:setIsSidebarOpen,
        tab:sidebarTab, setTab:setSidebarTab, quickOpen:isQuickCommandOpen, setQuickOpen:setIsQuickCommandOpen, toggleSidebar } = useProductNavigation({sidebarOpen:false,quickOpen:false});
    const [terminals, setTerminals] = useState<TerminalSession[]>([]);
    const [activeTerminalId, setActiveTerminalId] = useState<string | null>(null);
    useEffect(() => {
        if (!companionEnabled) return;
        const prev = prevTerminalStatusRef.current;
        const next = new Map<string, SessionStatus>();
        for (const term of terminals) {
            next.set(term.id, term.status);
            const before = prev.get(term.id);
            if (before !== SessionStatus.CONNECTED && term.status === SessionStatus.CONNECTED) {
                emitCompanionSignal({ type: 'happy', text: `已连上 ${term.title || '服务器'}，随时待命！` });
            } else if (before === SessionStatus.CONNECTED && term.status === SessionStatus.DISCONNECTED) {
                emitCompanionSignal({ type: 'alert', text: `已断开 ${term.title || '连接'}` });
            }
        }
        prevTerminalStatusRef.current = next;
    }, [terminals, companionEnabled]);
    const [workspaceController, setWorkspaceController] = useState<TerminalWorkspaceController>();
    const [workspaceClient,setWorkspaceClient]=useState('');
    const assistantDatabase=useAssistantDatabaseWorkspaces(workspaceClient,workspaceController);
    const assistantFiles=useAssistantFileWorkspaces(workspaceClient,workspaceController);
    const assistantPages: AssistantPageOption[] = [
        ...terminals.map(tab=>({kind:'terminal' as const,tabId:tab.id,connectionId:tab.connectionId || '',title:tab.title,
            description:tab.config?.host ? `${tab.config.host}:${tab.config.port || 22}` : 'SSH 终端',
            unavailable:tab.connectionId && tab.status==='connected'?undefined:'未连接'})),
        ...assistantDatabase.items.filter(w=>!w.dismissed).map(w=>({kind:'database' as const,tabId:w.id,connectionId:w.session.id,title:w.profile.name,
            description:`${w.profile.host}:${w.profile.port}`,unavailable:w.connected?undefined:'未连接'})),
        ...assistantFiles.items.filter(w=>!w.dismissed).map(w=>({kind:'file' as const,tabId:w.id,connectionId:w.endpoint.connectionId,title:`文件 · ${w.endpoint.title}`,
            description:w.remotePath || '文件工作区',unavailable:terminals.some(tab=>tab.id===w.endpoint.sessionId&&tab.connectionId===w.endpoint.connectionId&&tab.status==='connected')?undefined:'未连接'})),
    ];
    const databaseWorkspaces=useMemo(()=>[
        ...assistantFiles.items.map(w=>({id:w.id,restore:true,title:`文件 · ${w.endpoint.title}`,request:w.pending?w.revision:0,onClose:()=>{
            if(w.ownerTurn){void FileWorkspaceTakeover(w.id).catch(error=>setStatus(String(error)));return;}
            void FileWorkspaceDismiss(w.id).catch(error=>setStatus(String(error)));
        },render:()=> <AssistantFileWorkspaceView workspace={w} ready={assistantFiles.ready}/>})),
        {id:'database',title:'数据库',request:databaseRequest,render:()=> <Suspense fallback={<div style={{padding:20,color:'var(--text-muted)'}}>正在打开数据库…</div>}><DatabaseWorkspace runtime={wailsDatabaseRuntime}/></Suspense>},
        ...assistantDatabase.items.map(w=>({id:w.id,restore:true,title:`${w.profile.name} · AI`,request:w.pending?w.revision:0,onClose:()=>{
            if(w.ownerTurn){void confirmDialog.show({title:'接回数据库页签',message:'AI 正在使用此页签，先停止并接回？',confirmText:'停止并接回'}).then(ok=>{if(ok)void DatabaseWorkspaceTakeover(w.id);});return;}
            void confirmDialog.show({title:'关闭数据库页签',message:'关闭数据库页签？未提交事务可能回滚，保存的连接配置不会删除。',confirmText:'关闭',danger:true}).then(ok=>{if(ok)void DatabaseWorkspaceDismiss(w.id).catch(error=>setStatus(String(error)));});
        },render:()=> <AssistantDatabaseWorkspaceView workspace={w} ready={assistantDatabase.ready}/>})),
    ],[databaseRequest,assistantDatabase.items,assistantDatabase.ready,assistantFiles.items,assistantFiles.ready]);
    const [knowledgeTarget, setKnowledgeTarget] = useState<KnowledgeTarget | null>(null);
    const [troubleshootingState, setTroubleshootingState] = useState<{ active: boolean; topic: string }>({ active: false, topic: '' });
    const [isBroadcastMode, setIsBroadcastMode] = useState(false);
    const [broadcastIds, setBroadcastIds] = useState<string[]>([]);
    const [isConfirmCloseOpen, setIsConfirmCloseOpen] = useState(false);
    const [confirmCloseMessage, setConfirmCloseMessage] = useState("");
    const [completionDelay, setCompletionDelay] = useState(150);
    const [terminalConfig, setTerminalConfig] = useState<TerminalConfig>(() => normalizeTerminalConfig());
    // 主题初值读 localStorage（与 index.html 防闪屏脚本同源），保证 React 首帧与内联脚本一致。
    const [theme, setTheme] = useState<Theme>(() => readPersistedTheme());
    // 皮肤轴：与主题正交，独立前端键。桌面壳没有宿主令牌，所以宿主映射型皮肤不会出现在选项里。
    const [skin, setSkin] = useState<Skin>(() => readPersistedSkinChoice() ?? 'default');
    const [highlightRules, setHighlightRules] = useState<HighlightRule[]>([]);
    // 高亮规则存量校验：存在语法错/灾难正则（!canEnable）时，外层设置按钮亮红点，
    // 与 SettingsModal 内「突出显示」导航项的红点形成层层引导。直接由 highlightRules 派生，
    // 规则一变（含 JSON 直改后重新加载）即重算，无需额外同步。
    const highlightNeedsAttention = useMemo(
        () => highlightRules.some(r => !assessPattern(r.pattern || '').canEnable),
        [highlightRules]
    );
    const commandQueryShortcut = 'Ctrl+K';
    const { visible:isCommandQueryOpen, setVisible:setIsCommandQueryOpen, query:commandQueryText, setQuery:setCommandQueryText,
        loading:commandQueryLoading, result:commandQueryResult, error:commandQueryError, generate:generateCommand,
        copy:copyGeneratedCommand, type:typeGeneratedCommand } = useCommandQuery({
        generate:generateWailsCommand, type:command => {
            if (!activeTerminalId || !terminalRefs.current.has(activeTerminalId) || !(window as any).go?.main?.App?.Write) throw new Error('终端尚未就绪');
            handleQuickCommand(command);
        },
        copy:command => navigator.clipboard.writeText(command), warn:message => toast.warning(message),
        opened: () => { void CountServiceUsage('ctrl_k').catch(() => {}); },
 typed: () => { void CountServiceUsage('gui_command_typed').catch(() => {}); },
    }, activeTerminalId, commandQueryShortcut);
    // connectError 携带的额外信息：reopenNewConnect 标记「新建连接失败」（区别于重连失败），
    // failedConfigs 保存失败的配置，供关闭错误弹窗后带回 SmartConnectModal 编辑重试。
    const [connectErrors, setConnectErrors] = useState<{ title: string; message: string; reopenNewConnect?: boolean; failedConfigs?: ConnectionConfig[] }[]>([]);
    // 连接失败带回的配置：dismissConnectError 写入，SmartConnectModal 打开时作为 initialConfigs 预填。
    const [reconnectSeedConfigs, setReconnectSeedConfigs] = useState<ConnectionConfig[]>([]);
    const [parsedTimestamp, setParsedTimestamp] = useState<TimestampResult | null>(null);
    const [updateAvailable, setUpdateAvailable] = useState(false);
    const statusResetTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

    // Refs to hold latest state for callbacks
    const isBroadcastModeRef = useRef(isBroadcastMode);
    const broadcastIdsRef = useRef(broadcastIds);

    // Update refs when state changes
    useEffect(() => {
        isBroadcastModeRef.current = isBroadcastMode;
    }, [isBroadcastMode]);

    useEffect(() => {
        broadcastIdsRef.current = broadcastIds;
    }, [broadcastIds]);
    const terminalRefs = useRef(new Map<string, TerminalRef>());
    const terminalConfigStateRef = useRef<TerminalConfig>(terminalConfig);
    const terminalConfigSaveTimerRef = useRef<number | null>(null);

    const handleTerminalConfigChange = useCallback((nextConfig: TerminalConfig) => {
        const normalized = normalizeTerminalConfig(nextConfig);
        terminalConfigStateRef.current = normalized;
        setTerminalConfig(normalized);

        if (terminalConfigSaveTimerRef.current !== null) {
            window.clearTimeout(terminalConfigSaveTimerRef.current);
        }
        terminalConfigSaveTimerRef.current = window.setTimeout(async () => {
            terminalConfigSaveTimerRef.current = null;
            try {
                // @ts-ignore
                await window.go?.main?.App?.SaveTerminalConfig?.(terminalConfigStateRef.current);
            } catch (error) {
                console.error('Failed to save terminal settings:', error);
            }
        }, 350);
    }, []);

    const handleTerminalFontSizeChange = useCallback((fontSize: number) => {
        handleTerminalConfigChange({ ...terminalConfigStateRef.current, font_size: fontSize });
    }, [handleTerminalConfigChange]);

    useEffect(() => () => {
        if (terminalConfigSaveTimerRef.current !== null) {
            window.clearTimeout(terminalConfigSaveTimerRef.current);
        }
    }, []);
    const scheduleFitAll = useCallback((delay = 120) => {
        setTimeout(() => {
            terminalRefs.current.forEach(t => t.fit());
        }, delay);
    }, []);
    // 主题变化时广播到所有已打开终端（仿 scheduleFitAll 的全实例遍历范式）。
    // 新建的 tab 由 theme prop 经 FlexLayoutAdapter 透传覆盖。
    const applyThemeAll = useCallback((nextTheme: Theme) => {
        terminalRefs.current.forEach(t => t.applyTheme?.(nextTheme));
    }, []);

    // 主题驱动：写 data-theme 属性（CSS 变量据此切换）+ 持久化 localStorage +
    // 广播到所有终端实例。data-theme 与首屏内联脚本写的是同一属性，首帧已就位，这里负责后续切换。
    useEffect(() => {
        document.documentElement.dataset.theme = theme;
        persistTheme(theme);
        applyThemeAll(theme);
    }, [theme, applyThemeAll]);

    // 皮肤与明暗写在同一元素（<html>）但互不干涉：这里只写 data-skin。
    useEffect(() => {
        applySkin(skin, document.documentElement);
    }, [skin]);

    // 主题切换（顶栏快捷按钮 + 设置面板共用）：更新 state 并落盘后端。
    // useEffect([theme]) 会负责写 data-theme/localStorage/广播终端；这里只做持久化到配置文件。
    const themeSaveTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
    const handleSkinChange = useCallback((nextSkin: Skin) => {
        setSkin(nextSkin);
        persistSkin(nextSkin);
    }, []);

    const handleThemeChange = useCallback((nextTheme: Theme) => {
        setTheme(nextTheme);
        if (themeSaveTimerRef.current) clearTimeout(themeSaveTimerRef.current);
        themeSaveTimerRef.current = setTimeout(async () => {
            themeSaveTimerRef.current = null;
            try {
                // @ts-ignore
                const cfg = await window.go?.main?.App?.GetSettings?.();
                if (cfg) {
                    cfg.appearance = { theme: nextTheme };
                    // @ts-ignore
                    await window.go?.main?.App?.SaveSettings?.(cfg);
                }
            } catch (e) {
                console.error('Failed to save appearance:', e);
            }
        }, 200);
    }, []);
    const handleThemeToggle = useCallback(() => {
        handleThemeChange(theme === 'dark' ? 'light' : 'dark');
    }, [theme, handleThemeChange]);
    // Store unlisten functions for events
    const unlisteners = useRef(new Map<string, {connectionId:string;cancel:()=>void}>());
    const activeConnectError = connectErrors.length > 0 ? connectErrors[0] : null;

    const enqueueConnectError = (
        title: string,
        message: string,
        extra?: { reopenNewConnect?: boolean; failedConfigs?: ConnectionConfig[] }
    ) => {
        setConnectErrors(prev => [...prev, { title, message, ...extra }]);
    };

    const dismissConnectError = () => {
        // activeConnectError 是当前展示的错误（队列首条）。仅「新建连接失败」关闭后
        // 重开配置界面并带回失败配置；重连失败保持原行为，留在当前 tab。
        if (activeConnectError?.reopenNewConnect && activeConnectError.failedConfigs && activeConnectError.failedConfigs.length > 0) {
            setReconnectSeedConfigs(activeConnectError.failedConfigs);
            setIsSmartModalOpen(true);
        }
        setConnectErrors(prev => prev.slice(1));
    };

    const setStatusWithAutoReset = (message: string, timeoutMs = 3000) => {
        if (statusResetTimerRef.current) {
            clearTimeout(statusResetTimerRef.current);
            statusResetTimerRef.current = null;
        }
        setStatus(message);
        statusResetTimerRef.current = setTimeout(() => {
            setStatus(prev => (prev === message ? "就绪" : prev));
            statusResetTimerRef.current = null;
        }, timeoutMs);
    };

    useEffect(() => {
        // Listen for session closed events from backend
        let cancelClose: (() => void) | undefined;
        let cancelWorkspaceClose: (()=>void)|undefined;
        let cancelDisconnected: (() => void) | undefined;
        let cancelConfirmClose: (() => void) | undefined;

        // @ts-ignore
        if (window.runtime && window.runtime.EventsOn) {
            // @ts-ignore
            cancelClose = window.runtime.EventsOn("session-closed", (id: string) => {
                removeTerminal(id);
            });
            cancelWorkspaceClose=window.runtime.EventsOn("workspace-session-closed",(target:{tabId:string;connectionId:string})=>{
                removeTerminal(target.tabId,target.connectionId);
            });

            // Listen for session-disconnected events (保留会话，不关闭tab)
            // @ts-ignore
            cancelDisconnected = window.runtime.EventsOn("session-disconnected", (event: SessionDisconnectedEvent) => {
                console.debug("[App] Session disconnected:", event);
                setTerminals(prev => prev.map(t =>
                    t.id === event.sessionId && (!event.connectionId || !t.connectionId || t.connectionId === event.connectionId)
                        ? { ...t, status: SessionStatus.DISCONNECTED, disconnectReason: event.message }
                        : t
                ));
            });

            // Listen for confirm-close event from backend
            // @ts-ignore
            cancelConfirmClose = window.runtime.EventsOn("confirm-close", (data: any) => {
                console.debug("[App] Received confirm-close event:", data);
                setConfirmCloseMessage(data.message || "确定要关闭应用吗？");
                setIsConfirmCloseOpen(true);
            });
        }
        return () => {
            if (statusResetTimerRef.current) {
                clearTimeout(statusResetTimerRef.current);
                statusResetTimerRef.current = null;
            }
            if (cancelClose) cancelClose();
            cancelWorkspaceClose?.();
            if (cancelDisconnected) cancelDisconnected();
            if (cancelConfirmClose) cancelConfirmClose();
            // Cleanup all terminal listeners
            unlisteners.current.forEach(listener => listener.cancel());
            unlisteners.current.clear();
        };
    }, []);

    // Load settings on mount
    useEffect(() => {
        const loadSettings = async () => {
            try {
                // @ts-ignore
                if (window.go && window.go.main && window.go.main.App && window.go.main.App.GetSettings) {
                    // @ts-ignore
                    const cfg = await window.go.main.App.GetSettings();
                    setCompanionEnabled(cfg?.experimental?.companion_enabled !== false);
                    if (cfg && cfg.completion_delay !== undefined) {
                        setCompletionDelay(cfg.completion_delay);
                    }
                    if (cfg && cfg.terminal) {
                        const normalized = normalizeTerminalConfig(cfg.terminal);
                        terminalConfigStateRef.current = normalized;
                        setTerminalConfig(normalized);
                    }
                    if (cfg && cfg.appearance) {
                        // 后端权威值校正 localStorage（防止漂移/首访/跨设备）
                        const nextTheme = normalizeTheme(cfg.appearance.theme);
                        setTheme(nextTheme);
                    }
                    if (cfg && Array.isArray(cfg.highlight_rules)) {
                        setHighlightRules(cfg.highlight_rules);
                    }
                }
            } catch (e) {
                console.error('Failed to load settings:', e);
            }
        };
        loadSettings();

        // Check for updates on startup and then once per day at 08:00 local time.
        let updateCheckTimer: ReturnType<typeof setTimeout> | undefined;
        let disposed = false;

        const checkUpdate = async () => {
            try {
                // @ts-ignore
                const raw = await window.go?.main?.App?.CheckUpdate?.();
                if (disposed) return;
                if (raw) {
                    const result = typeof raw === 'string' ? JSON.parse(raw) : raw;
                    if (result.error) return;
                    setUpdateAvailable(!!result.hasUpdate);
                }
            } catch { /* silent */ }
        };

        const scheduleDailyUpdateCheck = () => {
            updateCheckTimer = setTimeout(async () => {
                await checkUpdate();
                if (!disposed) {
                    scheduleDailyUpdateCheck();
                }
            }, getDelayUntilNextDailyUpdateCheck());
        };

        checkUpdate();
        scheduleDailyUpdateCheck();

        return () => {
            disposed = true;
            if (updateCheckTimer) {
                clearTimeout(updateCheckTimer);
            }
        };
    }, []);

    const reconnect = useTerminalReconnect();
    const removeTerminal = useCallback((id: string, expectedConnection?: string) => {
        setTerminals(prev => prev.filter(t => t.id !== id || !!expectedConnection && t.connectionId !== expectedConnection));
        if (expectedConnection && unlisteners.current.get(id)?.connectionId !== expectedConnection) return;
        reconnect.cancel(id);
        setBroadcastIds(prev => prev.filter(bid => bid !== id));
        // Remove listener
        if (unlisteners.current.has(id)) {
            unlisteners.current.get(id)?.cancel();
            unlisteners.current.delete(id);
        }
        terminalRefs.current.delete(id);
    }, [reconnect.cancel]);

    const handleConnect = async (config: any) => {
        setStatus("正在连接...");
        try {
            // @ts-ignore
            if (window.go && window.go.main && window.go.main.App && window.go.main.App.Connect) {
                // @ts-ignore
                const result = await window.go.main.App.Connect(config);

                if (result.success) {
                    setStatus("已连接");
                    publishTerminal(result.sessionId, result.connectionId, config.name || `${config.user}@${config.host}`, config);

                } else {
                    setStatus("就绪");
                    const connectLabel = config?.name || (config?.user && config?.host ? `${config.user}@${config.host}` : (config?.host || '未知目标'));
                    enqueueConnectError(`连接失败：${connectLabel}`, result.message || '未知错误', {
                        reopenNewConnect: true,
                        failedConfigs: [config as ConnectionConfig],
                    });
                }
            } else {
                setStatus("就绪");
                enqueueConnectError("连接失败：运行时未就绪", "Wails 运行时未就绪", {
                    reopenNewConnect: true,
                    failedConfigs: [config as ConnectionConfig],
                });
            }
        } catch (e) {
            const errMsg = (e as any)?.message ? String((e as any).message) : String(e);
            setStatus("就绪");
            const connectLabel = config?.name || (config?.user && config?.host ? `${config.user}@${config.host}` : (config?.host || '未知目标'));
            enqueueConnectError(`连接失败：${connectLabel}`, errMsg || '未知错误', {
                reopenNewConnect: true,
                failedConfigs: [config as ConnectionConfig],
            });
        }
    };

    function publishTerminal(id: string, connectionId: string | undefined, title: string, config?: ConnectionConfig) {
        setTerminals(previous => previous.some(tab => tab.id === id) ? previous : [...previous, { id, connectionId, title, config, status: SessionStatus.CONNECTED }]);
        if (!unlisteners.current.has(id)) {
            const cancel = window.runtime.EventsOn(`terminal-data:${id}`, (data: string) => terminalRefs.current.get(id)?.write(data));
            unlisteners.current.set(id, {connectionId:connectionId || '',cancel});
        }
        flushTerminalInitialOutputFor(id);
    }
    useWorkspaceBridge({
        snapshot() {
            const presented = workspaceController?.presentedTerminal();
            const tabs = terminals.map(tab => ({ tabId: tab.id, connectionId: tab.connectionId || '', title: tab.title, status: tab.status, ready: tab.id === presented }));
            return { tabs, active: tabs.find(tab => tab.tabId === presented) || { tabId: '', connectionId: '' }, activeWorkspace: workspaceController?.presentedWorkspace?.() || '' };
        },
        open(tab: WorkspaceTab) { publishTerminal(tab.tabId, tab.connectionId, tab.title); },
        select: id => workspaceController?.selectTerminal(id) || false,
        discard(tab) {
            const current = terminals.find(item => item.id === tab.tabId);
            if (current && current.connectionId !== tab.connectionId) return;
            void WorkspaceDiscard(tab.tabId,tab.connectionId);
            removeTerminal(tab.tabId,tab.connectionId);
        },
    },setWorkspaceClient);

    const handleReconnect = async (sessionId: string) => {
        const term = terminals.find(t => t.id === sessionId);
        if (!term) {
            enqueueConnectError("重连失败", "会话配置不存在");
            return;
        }

        setStatus("正在重连...");
        await reconnect.run(sessionId, async () => {
            if (!window.go?.main?.App?.ReconnectSession) throw Error('运行时未就绪');
            return window.go.main.App.ReconnectSession(sessionId);
        }, result => {
            if (result.success) {
                // 重连复用同一个 xterm 实例：上一条会话若在全屏程序（vim/less/top）
                // 运行中断线，备用屏(1049)/应用光标键(DECCKM)/鼠标上报/括号粘贴等
                // 模式会残留在实例上，新会话的输出会被画进残留屏——滚动条消失、
                // 滚轮被翻译成 ^[OA/^[OB、提示符卡在屏中部无法滚到底（Issue #65/#67）。
                // 必须在新会话数据到达前（注册监听之前）先写入复位序列。
                writeTerminalModeReset(terminalRefs.current.get(sessionId));

                setStatus("已重连");
                // 更新状态为已连接
                setTerminals(prev => prev.map(t =>
                    t.id === sessionId
                        ? { ...t, status: SessionStatus.CONNECTED, connectionId: result.connectionId }
                        : t
                ));

                // 移除旧的监听器，避免重复接收数据
                const oldCancel = unlisteners.current.get(sessionId);
                if (oldCancel) {
                    oldCancel.cancel();
                }

                // 重新监听终端数据（使用原sessionId）
                // @ts-ignore
                const cancel = window.runtime.EventsOn(`terminal-data:${sessionId}`, (data: string) => {
                    terminalRefs.current.get(sessionId)?.write(data);
                });
                unlisteners.current.set(sessionId, {connectionId:result.connectionId,cancel});
                // 冲刷重连瞬间暂存的首段输出（终端已挂载，ref 立即可用）
                flushTerminalInitialOutputFor(sessionId);
            } else {
                setStatus("重连失败");
                enqueueConnectError("重连失败", result.message || '未知错误');
            }
        }, error => {
            setStatus("重连失败");
            const message = error instanceof Error ? error.message : String(error);
            enqueueConnectError("重连失败", message || '未知错误');
        });
    };

    const handleBatchConnect = (configs: ConnectionConfig[]) => {
        configs.forEach(config => handleConnect(config));
    };

    const handleParseIntent = async (input: string): Promise<ConnectionConfig[]> => {
        // @ts-ignore
        if (window.go && window.go.main && window.go.main.App && window.go.main.App.ParseIntent) {
            // @ts-ignore
            return await window.go.main.App.ParseIntent(input);
        }
        throw new Error("Wails 运行时未就绪");
    };

    const handleTerminalData = useCallback((id: string, data: string) => {
        // Protocol replies (CPR/DA/OSC color/DECRPM/DCS/XTWINOPS) and per-pane
        // local events (focus in/out, mouse reports) belong only to this PTY;
        // they must never be broadcast as user input to other nodes.
        if (shouldKeepTerminalDataLocal(data)) {
            window.go?.main?.App?.Write(id, data);
            return;
        }
        // Use Refs to get latest state inside callback closure
        const currentBroadcastMode = isBroadcastModeRef.current;
        const currentBroadcastIds = broadcastIdsRef.current;

        // If broadcast mode is on AND current terminal is in broadcast group
        if (currentBroadcastMode && currentBroadcastIds.includes(id)) {
            // @ts-ignore
            if (window.go && window.go.main && window.go.main.App && window.go.main.App.Broadcast) {
                // Ensure broadcastIds is an array of strings
                const targetIds = Array.from(currentBroadcastIds);

                // @ts-ignore
                window.go.main.App.Broadcast(targetIds, data);
            }
        } else {
            // Standard single terminal write
            // @ts-ignore
            if (window.go && window.go.main && window.go.main.App && window.go.main.App.Write) {
                // @ts-ignore
                window.go.main.App.Write(id, data);
            }
        }
    }, []);

    // 会话建立瞬间的首段输出（motd/banner/设备菜单）在后端闸门中暂存，
    // 等这里确认终端已挂载后触发冲刷，修复"连接首帧丢失"问题。
    const flushTerminalInitialOutputFor = (sessionId: string) => {
        flushTerminalInitialOutput(
            sessionId,
            () => terminalRefs.current.has(sessionId),
            (sid) => {
                // @ts-ignore
                if (window.go && window.go.main && window.go.main.App && window.go.main.App.TerminalOutputReady) {
                    // @ts-ignore
                    window.go.main.App.TerminalOutputReady(sid);
                }
            },
        );
    };

    const handleToggleBroadcast = (enabled: boolean) => {
        setIsBroadcastMode(enabled);
        if (enabled) {
            // Add all current terminals to broadcast group
            const allIds = terminals.map(t => t.id);
            setBroadcastIds(allIds);
        } else {
            // Clear broadcast group
            setBroadcastIds([]);
        }
    };

    // 从指定标签开启广播:广播组初始仅含该标签(区别于 handleToggleBroadcast 的"全选")
    // 用于标签右键菜单「开启广播(仅本标签)」入口。
    const handleStartBroadcastFrom = (id: string) => {
        setIsBroadcastMode(true);
        setBroadcastIds([id]);
    };

    const handleToggleTerminalBroadcast = (id: string) => {
        if (!isBroadcastMode) return;

        setBroadcastIds(prev => {
            if (prev.includes(id)) {
                const next = prev.filter(bid => bid !== id);
                // 退出最后一个标签后,广播组为空 → 自动关闭广播模式,
                // 避免"广播开着但组是空的"这种无意义状态。
                if (next.length === 0) {
                    setIsBroadcastMode(false);
                }
                return next;
            } else {
                return [...prev, id];
            }
        });
    };

    const handleQuickCommand = (command: string, commandId?: string, useVariables?: boolean) => {
        if (workspaceKindRef.current !== 'terminal') { toast.warning('请先切换到目标终端'); return; }
        const targetTerminalId = activeTerminalId;
        if (!targetTerminalId) {
            toast.warning("请先选择一个激活的终端");
            return;
        }

        const targetTerminal = terminalRefs.current.get(targetTerminalId);
        if (!targetTerminal) {
            toast.warning("请先选择一个激活的终端");
            return;
        }

        if (commandId && useVariables) {
            const tab = terminals.find(terminal => terminal.id === targetTerminalId);
            if (tab?.status !== SessionStatus.CONNECTED || !tab.connectionId) {
                toast.warning('请先连接当前终端');
                return;
            }
            const selection = targetTerminal.getSelection?.() ?? '';
            targetTerminal.prepareForExternalInput();
            void DispatchQuickCommandTemplate(commandId, targetTerminalId, tab.connectionId, selection)
                .then(result => { if (result.warning) toast.warning(result.warning); })
                .catch((error: unknown) => toast.error(String(error)));
            return;
        }

        targetTerminal.prepareForExternalInput();

        // @ts-ignore
        if (window.go && window.go.main && window.go.main.App && window.go.main.App.Write) {
            const payload = command.replace(/[\r\n]+$/g, '');
            // @ts-ignore
            if (commandId) {
                window.go.main.App.DispatchQuickCommand(commandId, [targetTerminalId]).then((result: {warning?:string}) => {if(result.warning)toast.warning(result.warning);}).catch((error: Error) => toast.error(String(error)));
            } else window.go.main.App.Write(targetTerminalId, payload);
        }
        setTimeout(() => {
            terminalRefs.current.get(targetTerminalId)?.focus();
        }, 0);
    };

    // 快捷命令广播执行（右键菜单「发送广播」）：广播模式开启时发到广播组，
    // 否则发到全部终端——免去先切广播模式再点命令的两步操作（issue #76）。
    const handleQuickCommandBroadcast = (command: string, commandId?: string) => {
        const targets = isBroadcastModeRef.current && broadcastIdsRef.current.length > 0
            ? Array.from(broadcastIdsRef.current)
            : terminals.map(t => t.id);
        if (targets.length === 0) {
            toast.warning("没有可发送的终端");
            return;
        }
        targets.forEach(id => terminalRefs.current.get(id)?.prepareForExternalInput());
        // @ts-ignore
        if (window.go && window.go.main && window.go.main.App && window.go.main.App.Broadcast) {
            const payload = command.replace(/[\r\n]+$/g, '');
            // @ts-ignore
            if (commandId) {
                window.go.main.App.DispatchQuickCommand(commandId, targets).then((result: {sent:number;failed:number;warning?:string}) => {
                    if(result.failed)toast.warning(`已发送到 ${result.sent} 个终端，${result.failed} 个发送失败`);else toast.success(`已广播发送到 ${result.sent} 个终端`);
                    if(result.warning)toast.warning(result.warning);
                }).catch((error:Error)=>toast.error(String(error)));
            } else window.go.main.App.Broadcast(targets, payload);
        }
        if(!commandId) toast.success(`已广播发送到 ${targets.length} 个终端`);
    };

    const handleOpenKnowledgeSource = useCallback((target: Omit<KnowledgeTarget, 'requestId'>) => {
        setKnowledgeTarget({ ...target, requestId: Date.now() });
        setSidebarTab('knowledge');
        setIsSidebarOpen(true);
    }, []);

    const handleCloseTerminal = useCallback((id: string) => {
        // Close session in backend
        // @ts-ignore
        if (window.go && window.go.main && window.go.main.App && window.go.main.App.CloseSession) {
            // @ts-ignore
            window.go.main.App.CloseSession(id);
        }
        // Remove from UI
        removeTerminal(id);
    }, [removeTerminal]);

    const handleRenameTerminal = useCallback((id: string, newTitle: string) => {
        setTerminals(prev => prev.map(t =>
            t.id === id ? { ...t, title: newTitle } : t
        ));
    }, []);

    const handleDuplicateTerminal = (id: string) => {
        const term = terminals.find(t => t.id === id);
        if (!term) return;

        // 复制标签 = 用同一份配置再开一个新会话（后端按已存配置重新拨号）。
        // 注意入参是运行态会话 ID，与已保存连接树无关——复制已保存连接走会话树右键菜单。
        if (window.go?.main?.App?.DuplicateTerminalSession) {
            window.go.main.App.DuplicateTerminalSession(id).then((result: main.ConnectResult) => {
                if (result.success) {
                    publishTerminal(result.sessionId, result.connectionId, `${term.title} (Copy)`, term.config);
                } else {
                    toast.error("复制失败: " + result.message);
                }
            });
        } else {
            toast.error("后端不支持复制会话");
        }
    };

    // Force layout update when sidebar toggles
    useEffect(() => {
        scheduleFitAll(300);
    }, [isSidebarOpen, scheduleFitAll]);

    // Force terminal resize when QuickCommandPanel toggles
    useEffect(() => {
        scheduleFitAll(350);
    }, [isQuickCommandOpen, scheduleFitAll]);

    const handleConfirmClose = () => {
        console.debug("[App] User confirmed close");
        setIsConfirmCloseOpen(false);
        // Call backend to force quit
        // @ts-ignore
        if (window.go && window.go.main && window.go.main.App && window.go.main.App.ForceQuit) {
            // @ts-ignore
            window.go.main.App.ForceQuit();
        }
    };

    const handleCancelClose = () => {
        console.debug("[App] User cancelled close");
        setIsConfirmCloseOpen(false);
    };

    return (
        <ProductFrame id="app"
            toolbar={<ProductToolbar status={status} theme={theme} onNewConnection={() => setIsSmartModalOpen(true)} onThemeToggle={handleThemeToggle} onSettings={() => { setSettingsInitialTab('llm'); setIsSettingsOpen(true); }} updateAvailable={updateAvailable} highlightNeedsAttention={highlightNeedsAttention} parsedTimestamp={parsedTimestamp} />}
            terminal={<FlexLayoutAdapter
                            onWorkspaceController={setWorkspaceController}
                            terminalBadges={Object.fromEntries([...assistantDatabase.items,...assistantFiles.items].filter(w=>w.ownerTurn).map(w=>[w.id,'AI 操作中']))}
                            workspaces={databaseWorkspaces}
                            onWorkspaceFocusChange={setWorkspaceKind}
                            terminals={terminals}
                            onTerminalData={handleTerminalData}
                            terminalRefs={terminalRefs}
                            onCloseTerminal={handleCloseTerminal}
                            onRenameTerminal={handleRenameTerminal}
                            onDuplicateTerminal={handleDuplicateTerminal}
                            activeTerminalId={activeTerminalId}
                            onActiveTerminalChange={setActiveTerminalId}
                            onReconnect={handleReconnect}
                            isBroadcastMode={isBroadcastMode}
                            broadcastIds={broadcastIds}
                            onToggleTerminalBroadcast={handleToggleTerminalBroadcast}
                            onStartBroadcastFrom={handleStartBroadcastFrom}
                            completionDelay={completionDelay}
                            terminalConfig={terminalConfig}
                            onTerminalFontSizeChange={handleTerminalFontSizeChange}
                            highlightRules={highlightRules}
                            theme={theme}
                            onSelectionParsed={setParsedTimestamp}
                        />}
            quickCommands={<QuickCommandPanel
                        isOpen={isQuickCommandOpen}
                        onExecute={(command, commandId, useVariables) => {if(activeTerminalId && terminalRefs.current.has(activeTerminalId)){void CountServiceUsage('quick_command').catch(()=>{});}handleQuickCommand(command, commandId, useVariables);}}
                        onBroadcast={command => {if(terminals.length){void CountServiceUsage('quick_command').catch(()=>{});}handleQuickCommandBroadcast(command);}}
                    />}
            sidebar={<Sidebar
                    companionEnabled={companionEnabled}
                    companionHost={wailsCompanionHost}
                    socialHost={wailsSocialHost}
                    onManageCompanion={() => { setSettingsInitialTab(companionEnabled ? 'achievements' : 'experimental'); setIsSettingsOpen(true); }}
                    isOpen={isSidebarOpen}
                    activeTab={sidebarTab}
                    onToggle={() => setIsSidebarOpen(!isSidebarOpen)}
                    onConnect={(config) => handleBatchConnect([config])}
                    activeTerminalId={workspaceKind === 'terminal' ? activeTerminalId : null}
                    activeWorkspaceTitle={databaseWorkspaces.find(workspace=>workspace.id===workspaceKind)?.title}
                    terminals={terminals}
                    pageOptions={assistantPages}
                    activePageReference={workspaceKind==='terminal'?undefined:assistantPages.find(page=>page.tabId===workspaceKind)}
                    onTypeCommand={handleQuickCommand}
                    onOpenKnowledgeSource={handleOpenKnowledgeSource}
                    knowledgeTarget={knowledgeTarget}
                    onTroubleshootingChange={setTroubleshootingState}
                />}
            navigation={<ProductNavigation onOpenDatabase={() => { setDatabaseRequest(v => v + 1); setIsSidebarOpen(false); }} databaseSelected={workspaceKind === 'database'} companionHost={wailsCompanionHost} companionEnabled={companionEnabled} companionFloating={companionEnabled && !companionDocked} companionDocked={companionEnabled && companionDocked} onSummonCompanion={() => setCompanionDocked(false)} isSidebarOpen={isSidebarOpen} sidebarTab={sidebarTab} toggleSidebar={toggleSidebar} isQuickCommandOpen={isQuickCommandOpen} onToggleQuickCommands={() => setIsQuickCommandOpen(!isQuickCommandOpen)} troubleshootingActive={troubleshootingState.active} troubleshootingTopic={troubleshootingState.topic} />}
            footer={<BottomBar onOpenServiceSettings={() => {
                setSettingsInitialTab('servicecenter');
                setIsSettingsOpen(true);
            }} />}
        >

            <SmartConnectModal
                isOpen={isSmartModalOpen}
                onClose={() => {
                    setIsSmartModalOpen(false);
                    setReconnectSeedConfigs([]);
                }}
                onConnect={handleBatchConnect}
                onParse={handleParseIntent}
                initialConfigs={reconnectSeedConfigs}
            />

            <StartupConsent />
            <FloatingCompanion
                host={wailsCompanionHost}
                enabled={companionEnabled}
                docked={companionDocked}
                onDockedChange={setCompanionDocked}
                onOpenChat={() => {
                    setSidebarTab('chat');
                    setIsSidebarOpen(true);
                }}
                onManage={() => {
                    setSettingsInitialTab(companionEnabled ? 'achievements' : 'experimental');
                    setIsSettingsOpen(true);
                }}
            />
            <SettingsModal
                isOpen={isSettingsOpen}
                initialTab={settingsInitialTab}
                onClose={() => {
                    setIsSettingsOpen(false);
                    setSettingsInitialTab('llm');
                }}
                isBroadcastMode={isBroadcastMode}
                onToggleBroadcast={handleToggleBroadcast}
                onCompletionDelayChange={setCompletionDelay}
                onCompanionEnabledChange={setCompanionEnabled}
                onHighlightRulesChange={setHighlightRules}
                onTerminalConfigChange={handleTerminalConfigChange}
                theme={theme}
                onThemeChange={handleThemeChange}
                skin={skin}
                onSkinChange={handleSkinChange}
                updateAvailable={updateAvailable}
            />

            <ConfirmCloseModal
                isOpen={isConfirmCloseOpen}
                message={confirmCloseMessage}
                onConfirm={handleConfirmClose}
                onCancel={handleCancelClose}
            />

            <ConnectErrorModal
                isOpen={!!activeConnectError}
                title={activeConnectError?.title || ''}
                message={activeConnectError?.message || ''}
                onClose={dismissConnectError}
            />

            <CommandQueryOverlay
                visible={isCommandQueryOpen}
                query={commandQueryText}
                loading={commandQueryLoading}
                result={commandQueryResult}
                error={commandQueryError}
                onQueryChange={setCommandQueryText}
                onGenerate={generateCommand}
                onRegenerate={generateCommand}
                onCopy={copyGeneratedCommand}
                onType={typeGeneratedCommand}
                onClose={() => setIsCommandQueryOpen(false)}
                onSelectHistory={(entry) => {
                    setIsCommandQueryOpen(false);
                    handleQuickCommand(entry.command);
                }}
            />
        </ProductFrame>
    );
}


export default App;
