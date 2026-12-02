import React, { useState, useRef } from 'react';
import { CompanionAssistantHeader } from '../../../../frontend-shell/src/ui/companion/CompanionEntry';
import type { SocialHost } from '../../../../frontend-shell/src/companion/socialHost';
import type { CompanionHost } from '../../../../frontend-shell/src/companion/types';
import type { ProductTab } from '../../../../frontend-shell/src/ui/product/ProductChrome';
import { ProductSidebar } from '../../../../frontend-shell/src/ui/product/ProductSidebar';
import SessionManager from './SessionManager';
import TroubleshootingPanel from './TroubleshootingPanel';
import AIChatPanel from './AIChatPanel';
import KnowledgeBrowser from './KnowledgeBrowser';
import ScriptRecordingPanel from '../ScriptPanel/ScriptRecordingPanel';
import ScriptListPanel from '../ScriptPanel/ScriptListPanel';
import ScriptEditorModal from '../ScriptPanel/ScriptEditorModal';
import { ConnectionConfig } from '../../types';
import { useToast } from '../Toast/Toast';
import { confirmDialog } from '../ConfirmDialog/ConfirmDialog';
import { KnowledgeTarget } from '../AI';
import type { AssistantPageOption, AssistantPageReference } from '../../../../frontend-shell/src/assistant/runtime';

type SidebarTab = ProductTab;

interface TerminalSessionLite {
    id: string;
    title: string;
    connectionId?: string;
    status?: string;
}

interface SidebarProps {
    companionHost: CompanionHost;
    socialHost: SocialHost;
    companionEnabled: boolean;
    onManageCompanion(): void;
    isOpen: boolean;
    activeTab: SidebarTab;
    onToggle: () => void;
    onConnect: (config: ConnectionConfig) => void;
    activeTerminalId: string | null;
    terminals: TerminalSessionLite[];
    activeWorkspaceTitle?: string;
    pageOptions?: AssistantPageOption[];
    activePageReference?: AssistantPageReference;
    onTypeCommand?: (command: string) => void;
    onOpenKnowledgeSource?: (target: Omit<KnowledgeTarget, 'requestId'>) => void;
    knowledgeTarget?: KnowledgeTarget | null;
    onTroubleshootingChange?: (state: { active: boolean; topic: string }) => void;
}

const Sidebar: React.FC<SidebarProps> = ({
    isOpen, activeTab, onToggle, onConnect, activeTerminalId, terminals, activeWorkspaceTitle, pageOptions, activePageReference,
    onTypeCommand, onOpenKnowledgeSource, knowledgeTarget, companionHost, socialHost, companionEnabled, onManageCompanion, onTroubleshootingChange,
}) => {
    const [editingScriptId, setEditingScriptId] = useState<string | null>(null);
    const scriptListRef = useRef<any>(null);
    const toast = useToast();

    const handleEditScript = (scriptId: string) => {
        setEditingScriptId(scriptId);
    };

    const handleCloseEditor = () => {
        setEditingScriptId(null);
    };

    const handleSaveScript = () => {
        // 刷新脚本列表
        if (scriptListRef.current) {
            scriptListRef.current.loadScripts();
        }
    };

    const handleReplayScript = async (scriptId: string) => {
        if (!activeTerminalId) {
            toast.warning('请先连接到SSH会话');
            return;
        }

        const ok = await confirmDialog.show({
            title: '回放脚本',
            message: '确定要在当前会话中回放此脚本吗？',
            confirmText: '回放',
            danger: false,
        });
        if (!ok) return;

        try {
            // @ts-ignore
            await window.go.main.App.ReplayScript(scriptId, activeTerminalId);
            toast.success('脚本回放完成');
        } catch (err: any) {
            toast.error('回放失败: ' + err.message);
        }
    };

    const handleRecordingComplete = () => {
        // 录制完成后刷新脚本列表
        if (scriptListRef.current) {
            scriptListRef.current.loadScripts();
        }
    };

    return (
        <>
        <ProductSidebar isOpen={isOpen} activeTab={activeTab} onToggle={onToggle} chatTitle={companionEnabled ? '伙伴助手' : 'AI 助手'} showHeader={activeTab !== 'chat'}>
                        {/* SessionManager might not need persistence, but we can keep it consistent */}
                        <div style={{ display: activeTab === 'sessions' ? 'flex' : 'none', flex: 1, flexDirection: 'column', height: '100%', overflow: 'hidden' }}>
                             <SessionManager onConnect={onConnect} />
                        </div>

                        {/* Always mounted, toggled visibility */}
                        <div style={{ display: activeTab === 'troubleshoot' ? 'flex' : 'none', flex: 1, flexDirection: 'column', height: '100%', overflow: 'hidden' }}>
                            <TroubleshootingPanel
                                activeTerminalTitle={terminals.find(terminal => terminal.id === activeTerminalId)?.title}
                                onTypeCommand={onTypeCommand}
                                onOpenSource={onOpenKnowledgeSource}
                                onInvestigationChange={onTroubleshootingChange}
                            />
                        </div>

                        <div style={{ display: activeTab === 'chat' ? 'flex' : 'none', flex: 1, flexDirection: 'column', height: '100%', overflow: 'hidden' }}>
                            <AIChatPanel
                                terminalTabs={terminals}
                                pageOptions={pageOptions}
                                activePageReference={activePageReference}
                                renderHeader={actions => <CompanionAssistantHeader actions={actions} socialHost={socialHost} host={companionHost} enabled={companionEnabled} visible={isOpen && activeTab === 'chat'} onManage={onManageCompanion} hideShowcase />}
                                onClose={onToggle}
                                activeTerminalTitle={terminals.find(terminal => terminal.id === activeTerminalId)?.title}
                                activeTerminalStatus={terminals.find(terminal => terminal.id === activeTerminalId)?.status}
                                activeWorkspaceTitle={activeWorkspaceTitle}
                                activeTerminalTarget={(() => {const terminal = terminals.find(terminal => terminal.id === activeTerminalId); return terminal?.connectionId && terminal.status !== 'disconnected' ? {tabId: terminal.id, connectionId: terminal.connectionId} : undefined;})()}
                            />
                        </div>

                        {/* Knowledge Browser */}
                        <div style={{ display: activeTab === 'knowledge' ? 'flex' : 'none', flex: 1, flexDirection: 'column', height: '100%', overflow: 'hidden' }}>
                            <KnowledgeBrowser target={knowledgeTarget} />
                        </div>

                        {/* Script Recording Panel */}
                        <div style={{ display: activeTab === 'script' ? 'flex' : 'none', flex: 1, flexDirection: 'column', height: '100%', overflow: 'hidden' }}>
                            <ScriptRecordingPanel
                                activeSessionId={activeTerminalId}
                                onRecordingComplete={handleRecordingComplete}
                            />
                            <ScriptListPanel
                                ref={scriptListRef}
                                activeSessionId={activeTerminalId}
                                onEditScript={handleEditScript}
                                onReplayScript={handleReplayScript}
                            />
                        </div>
        </ProductSidebar>

        {/* Script Editor Modal */}
        <ScriptEditorModal
            isOpen={editingScriptId !== null}
            scriptId={editingScriptId}
            onClose={handleCloseEditor}
            onSave={handleSaveScript}
        />
        </>
    );
};

export default Sidebar;
