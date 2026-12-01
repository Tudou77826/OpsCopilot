import React, { useState, useEffect, useRef, useMemo } from 'react';
import { colors, radius, font, btnPrimary, modalOverlay } from '../settingsStyles';
import Switch from '../Switch';
import { WhitelistConfig, Policy, Command } from './types';
import './commandWhitelistEditor.css';

interface CommandWhitelistPanelProps {
  onSave?: () => void;
}

const CommandWhitelistPanel: React.FC<CommandWhitelistPanelProps> = ({ onSave }) => {
  const [config, setConfig] = useState<WhitelistConfig | null>(null);
  const [loading, setLoading] = useState(false);
  const [saveStatus, setSaveStatus] = useState<'idle' | 'saving' | 'saved' | 'error'>('idle');
  const [expandedPolicy, setExpandedPolicy] = useState<string | null>(null);
  const [editingPolicy, setEditingPolicy] = useState<Policy | null>(null);
  // IP 查询相关状态
  const [ipQuery, setIpQuery] = useState('');
  const [ipQueryResult, setIpQueryResult] = useState<Policy[] | null>(null);
  const [ipQueryError, setIpQueryError] = useState('');
  // 用于防抖保存
  const saveTimeoutRef = useRef<NodeJS.Timeout | null>(null);
  // 追踪初始加载是否完成
  const initialLoadCompleteRef = useRef(false);
  // 保存上一次的配置，用于比较是否有变化
  const prevConfigRef = useRef<string>('');
  // IP 查询防抖
  const ipQueryTimeoutRef = useRef<NodeJS.Timeout | null>(null);

  useEffect(() => {
    loadConfig();
  }, []);

  // 自动保存（防抖）
  useEffect(() => {
    // 跳过初始加载完成前的保存
    if (!initialLoadCompleteRef.current) {
      return;
    }
    if (!config) return;

    // 检查配置是否真的有变化
    const configStr = JSON.stringify(config);
    if (configStr === prevConfigRef.current) {
      return;
    }
    prevConfigRef.current = configStr;

    // 清除之前的定时器
    if (saveTimeoutRef.current) {
      clearTimeout(saveTimeoutRef.current);
    }

    // 设置新的防抖保存
    setSaveStatus('saving');
    saveTimeoutRef.current = setTimeout(async () => {
      try {
        // @ts-ignore
        await window.go.main.App.SaveCommandWhitelist(config);
        setSaveStatus('saved');
        onSave?.();
        // 3秒后清除状态
        setTimeout(() => setSaveStatus('idle'), 3000);
      } catch (err) {
        console.error('自动保存失败:', err);
        setSaveStatus('error');
      }
    }, 500); // 500ms 防抖

    return () => {
      if (saveTimeoutRef.current) {
        clearTimeout(saveTimeoutRef.current);
      }
    };
  }, [config]);

  const loadConfig = async () => {
    setLoading(true);
    try {
      // @ts-ignore
      const result = await window.go.main.App.GetCommandWhitelist();
      setConfig(result);
      // 记录初始配置，用于后续比较
      prevConfigRef.current = JSON.stringify(result);
      // 标记初始加载完成
      initialLoadCompleteRef.current = true;
    } catch (err) {
      console.error('加载配置失败:', err);
    } finally {
      setLoading(false);
    }
  };

  // IP 查询:输入合法 IP 时 debounce 300ms 后调用后端
  useEffect(() => {
    if (ipQueryTimeoutRef.current) {
      clearTimeout(ipQueryTimeoutRef.current);
    }
    const trimmed = ipQuery.trim();
    if (!trimmed) {
      setIpQueryResult(null);
      setIpQueryError('');
      return;
    }
    // 简单 IPv4 校验
    const ipv4Regex = /^(\d{1,3}\.){3}\d{1,3}$/;
    if (!ipv4Regex.test(trimmed) || trimmed.split('.').some(p => Number(p) > 255)) {
      setIpQueryResult(null);
      setIpQueryError('IP 格式不正确,请输入合法 IPv4 地址');
      return;
    }
    ipQueryTimeoutRef.current = setTimeout(async () => {
      try {
        // @ts-ignore
        const policies = await window.go.main.App.GetPoliciesForIP(trimmed);
        setIpQueryResult(policies || []);
        setIpQueryError('');
      } catch (err) {
        console.error('IP 查询失败:', err);
        setIpQueryResult(null);
        setIpQueryError('查询失败: ' + err);
      }
    }, 300);

    return () => {
      if (ipQueryTimeoutRef.current) {
        clearTimeout(ipQueryTimeoutRef.current);
      }
    };
  }, [ipQuery]);

  const handleAddPolicy = () => {
    if (!config) return;
    const newPolicy: Policy = {
      id: `policy-${Date.now()}`,
      name: '新策略',
      description: '',
      ip_ranges: [],
      commands: [],
    };
    setConfig({
      ...config,
      policies: [...config.policies, newPolicy],
    });
    setEditingPolicy(newPolicy);
  };

  const handleDeletePolicy = (policyId: string) => {
    if (!config) return;
    setConfig({
      ...config,
      policies: config.policies.filter(p => p.id !== policyId),
    });
  };

  const handleUpdatePolicy = (updatedPolicy: Policy) => {
    if (!config) return;
    setConfig({
      ...config,
      policies: config.policies.map(p => p.id === updatedPolicy.id ? updatedPolicy : p),
    });
    setEditingPolicy(null);
  };

  const toggleCommand = (policyId: string, cmdIndex: number) => {
    if (!config) return;
    setConfig({
      ...config,
      policies: config.policies.map(p => {
        if (p.id === policyId) {
          const newCommands = [...p.commands];
          newCommands[cmdIndex] = { ...newCommands[cmdIndex], enabled: !newCommands[cmdIndex].enabled };
          return { ...p, commands: newCommands };
        }
        return p;
      }),
    });
  };

  const getCategoryColor = (category: string) => {
    return category === 'read_only' ? 'var(--success)' : 'var(--warning)';
  };

  if (loading) {
    return <div style={styles.loading}>加载中...</div>;
  }

  if (!config) {
    return <div style={styles.loading}>无法加载配置</div>;
  }

  return (
    <div style={styles.container}>
      {/* IP 查询 */}
      <div style={styles.section}>
        <div style={styles.toolbar}>
          <span style={styles.sectionTitle}>按 IP 查询匹配策略</span>
        </div>
        <div style={styles.ipQueryDesc}>输入服务器 IP,实时展示该 IP 命中的所有策略</div>
        <div style={styles.ipQueryRow}>
          <input
            style={styles.input}
            placeholder="例如:38.1.2.3"
            value={ipQuery}
            onChange={e => setIpQuery(e.target.value)}
          />
          {ipQuery && (
            <button style={styles.ipQueryClear} onClick={() => setIpQuery('')}>×</button>
          )}
        </div>
        {ipQueryError && (
          <div style={styles.ipQueryError}>{ipQueryError}</div>
        )}
        {ipQueryResult && (
          <div style={styles.ipQueryResultBox}>
            {ipQueryResult.length === 0 ? (
              <div style={styles.ipQueryEmpty}>
                该 IP 未匹配任何策略,执行命令将被拒绝
              </div>
            ) : (
              <>
                <div style={styles.ipQueryCount}>
                  共匹配 {ipQueryResult.length} 个策略
                </div>
                {ipQueryResult.map(p => {
                  const enabledCount = p.commands.filter(c => c.enabled).length;
                  return (
                    <div key={p.id} style={styles.ipQueryPolicyItem}>
                      <span style={styles.ipQueryPolicyName}>{p.name}</span>
                      <span style={styles.ipQueryPolicyMeta}>
                        {enabledCount} / {p.commands.length} 条命令
                      </span>
                    </div>
                  );
                })}
              </>
            )}
          </div>
        )}
      </div>

      {/* 策略列表 */}
      <div style={styles.section}>
        <div style={styles.toolbar}>
          <span style={styles.sectionTitle}>策略列表</span>
          <button onClick={handleAddPolicy} style={styles.primaryBtn}>
            + 添加策略
          </button>
        </div>

        <div style={styles.policyList}>
          {config.policies.map((policy) => (
            <div key={policy.id} style={styles.policyItem}>
              {/* 策略头部 */}
              <div
                onClick={() => setExpandedPolicy(expandedPolicy === policy.id ? null : policy.id)}
                style={styles.policyHeader}
              >
                <div style={styles.policyInfo}>
                  <div style={styles.policyName}>{policy.name}</div>
                  <div style={styles.policyMeta}>
                    <span>IP 段: {policy.ip_ranges.length > 0 ? policy.ip_ranges.join(', ') : '未配置'}</span>
                    <span style={styles.metaSeparator}>|</span>
                    <span>命令: {policy.commands.filter(c => c.enabled).length}/{policy.commands.length}</span>
                  </div>
                </div>
                <div style={styles.policyActions}>
                  <button
                    onClick={(e) => {
                      e.stopPropagation();
                      setEditingPolicy(policy);
                    }}
                    style={styles.editBtn}
                  >
                    编辑
                  </button>
                  {policy.id !== 'default' && (
                    <button
                      onClick={(e) => {
                        e.stopPropagation();
                        handleDeletePolicy(policy.id);
                      }}
                      style={styles.deleteBtn}
                    >
                      删除
                    </button>
                  )}
                  <span style={styles.expandIcon}>
                    {expandedPolicy === policy.id ? '▾' : '▸'}
                  </span>
                </div>
              </div>

              {/* 策略详情（展开时显示） */}
              {expandedPolicy === policy.id && (
                <div style={styles.policyContent}>
                  {policy.description && (
                    <div style={styles.policyDesc}>{policy.description}</div>
                  )}
                  <div style={styles.commandSection}>
                    <div style={styles.commandSectionTitle}>命令规则</div>
                    {policy.commands.length === 0 ? (
                      <div style={styles.emptyText}>暂无命令规则</div>
                    ) : (
                      <div style={styles.commandList}>
                        {policy.commands.map((cmd, idx) => (
                          <div key={idx} style={styles.commandItem}>
                            <div style={styles.commandInfo}>
                              <code style={styles.commandPattern}>{cmd.pattern}</code>
                              <span style={{
                                ...styles.categoryBadge,
                                backgroundColor: getCategoryColor(cmd.category),
                              }}>
                                {cmd.category === 'read_only' ? '只读' : '写入'}
                              </span>
                              <span style={styles.commandDesc}>{cmd.description}</span>
                            </div>
                            <Switch
                              size="small"
                              checked={cmd.enabled}
                              onChange={() => toggleCommand(policy.id, idx)}
                            />
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                </div>
              )}
            </div>
          ))}
        </div>
      </div>

      {/* 保存状态指示器 */}
      {saveStatus !== 'idle' && (
        <div style={{
          ...styles.saveStatus,
          ...(saveStatus === 'saving' ? styles.saveStatusSaving : {}),
          ...(saveStatus === 'saved' ? styles.saveStatusSaved : {}),
          ...(saveStatus === 'error' ? styles.saveStatusError : {}),
        }}>
          {saveStatus === 'saving' && '保存中...'}
          {saveStatus === 'saved' && '已保存'}
          {saveStatus === 'error' && '保存失败'}
        </div>
      )}

      {/* 策略编辑模态框 */}
      {editingPolicy && (
        <PolicyEditor
          policy={editingPolicy}
          onSave={handleUpdatePolicy}
          onCancel={() => setEditingPolicy(null)}
        />
      )}
    </div>
  );
};

// 策略编辑器组件
const PolicyEditor: React.FC<{
  policy: Policy;
  onSave: (policy: Policy) => void;
  onCancel: () => void;
}> = ({ policy, onSave, onCancel }) => {
  const [editing, setEditing] = useState<Policy>({
    ...policy,
    ip_ranges: [...policy.ip_ranges],
    commands: policy.commands.map(c => ({ ...c })),
  });
  const [newIPRange, setNewIPRange] = useState('');
  const [showCidrHelp, setShowCidrHelp] = useState(false);
  const [ruleSearch, setRuleSearch] = useState('');
  const [ruleCategoryFilter, setRuleCategoryFilter] = useState<'all' | 'read_only' | 'write'>('all');
  const [patternError, setPatternError] = useState('');
  const [newCommand, setNewCommand] = useState<Partial<Command>>({
    pattern: '',
    category: 'read_only',
    description: '',
    enabled: true,
  });

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onCancel();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [onCancel]);

  const handleAddIPRange = () => {
    const parts = newIPRange
      .split(/[\s,;，；]+/)
      .map(s => s.trim())
      .filter(Boolean);
    if (parts.length === 0) return;
    const existing = new Set(editing.ip_ranges);
    const next = [...editing.ip_ranges];
    for (const part of parts) {
      if (!existing.has(part)) {
        existing.add(part);
        next.push(part);
      }
    }
    setEditing({
      ...editing,
      ip_ranges: next,
    });
    setNewIPRange('');
  };

  const handleRemoveIPRange = (index: number) => {
    setEditing({
      ...editing,
      ip_ranges: editing.ip_ranges.filter((_, i) => i !== index),
    });
  };

  const handleAddCommand = () => {
    const trimmed = newCommand.pattern?.trim() || '';
    if (!trimmed) return;
    try {
      new RegExp(trimmed);
    } catch (e: any) {
      setPatternError(`正则表达式无效: ${e?.message || '语法错误'}`);
      return;
    }
    setPatternError('');
    setEditing({
      ...editing,
      commands: [
        {
          pattern: trimmed,
          category: (newCommand.category || 'read_only') as 'read_only' | 'write',
          description: newCommand.description?.trim() || '',
          enabled: true,
        },
        ...editing.commands,
      ],
    });
    setNewCommand({
      pattern: '',
      category: newCommand.category || 'read_only',
      description: '',
      enabled: true,
    });
  };

  const handleRemoveCommand = (index: number) => {
    setEditing({
      ...editing,
      commands: editing.commands.filter((_, i) => i !== index),
    });
  };

  const handleToggleCommandCategory = (index: number) => {
    setEditing({
      ...editing,
      commands: editing.commands.map((cmd, i) =>
        i === index
          ? { ...cmd, category: cmd.category === 'read_only' ? 'write' : 'read_only' }
          : cmd,
      ),
    });
  };

  const ruleCounts = useMemo(() => {
    let readOnly = 0;
    let write = 0;
    for (const cmd of editing.commands) {
      if (cmd.category === 'read_only') readOnly++;
      else write++;
    }
    return { total: editing.commands.length, readOnly, write };
  }, [editing.commands]);

  const filteredCommands = useMemo(() => {
    const q = ruleSearch.trim().toLowerCase();
    return editing.commands
      .map((cmd, index) => ({ cmd, index }))
      .filter(({ cmd }) => {
        if (ruleCategoryFilter !== 'all' && cmd.category !== ruleCategoryFilter) return false;
        if (!q) return true;
        return (
          cmd.pattern.toLowerCase().includes(q) ||
          (cmd.description || '').toLowerCase().includes(q)
        );
      });
  }, [editing.commands, ruleCategoryFilter, ruleSearch]);

  return (
    <div style={modalOverlay}>
      <div className="cw-editor-modal" role="dialog" aria-modal="true" aria-label="编辑策略">
        <div className="cw-editor-header">
          <div className="cw-editor-header-left">
            <h3 className="cw-editor-title">编辑策略</h3>
            <span className="cw-editor-subtitle">
              {editing.ip_ranges.length} 个 IP 段 · {ruleCounts.total} 条命令规则
            </span>
          </div>
          <button type="button" onClick={onCancel} className="cw-editor-close" aria-label="关闭">×</button>
        </div>

        {/* 顶部基本信息 + IP 段（固定区，不套双层滚动条） */}
        <div className="cw-editor-top">
          <div className="cw-meta-grid">
            <div className="cw-field">
              <label className="cw-label" htmlFor="cw-policy-name">策略名称</label>
              <input
                id="cw-policy-name"
                type="text"
                value={editing.name}
                onChange={(e) => setEditing({ ...editing, name: e.target.value })}
                className="cw-input"
              />
            </div>

            <div className="cw-field">
              <label className="cw-label" htmlFor="cw-policy-desc">描述</label>
              <input
                id="cw-policy-desc"
                type="text"
                value={editing.description}
                onChange={(e) => setEditing({ ...editing, description: e.target.value })}
                className="cw-input"
                placeholder="可选的策略描述"
              />
            </div>
          </div>

          <div className="cw-field">
            <div className="cw-field-header">
              <span className="cw-label-wrap">
                <label className="cw-label" htmlFor="cw-ip-input">
                  IP 段{editing.ip_ranges.length > 0 ? ` (${editing.ip_ranges.length})` : ''}
                </label>
                <span className="cw-hint">支持 CIDR（如 192.168.1.0/24）、* 或逗号分隔批量添加</span>
                <button
                  type="button"
                  className="cw-help-btn"
                  onClick={() => setShowCidrHelp(!showCidrHelp)}
                  title="查看 CIDR 说明"
                  aria-label="查看 CIDR 说明"
                >
                  ?
                </button>
              </span>
            </div>

            {showCidrHelp && (
              <div className="cw-help-box">
                <div><code>192.168.1.0/24</code> 匹配同网段 254 个地址 · <code>10.0.0.0/8</code> 匹配 10.x.x.x · <code>*</code> 匹配所有 IP</div>
              </div>
            )}

            <div className="cw-ip-row">
              <input
                id="cw-ip-input"
                type="text"
                value={newIPRange}
                onChange={(e) => setNewIPRange(e.target.value)}
                onKeyDown={(e) => e.key === 'Enter' && handleAddIPRange()}
                placeholder="例如: 192.168.1.0/24，多个可用逗号或空格分隔"
                className="cw-input cw-input-mono cw-ip-input"
              />
              <button
                type="button"
                onClick={handleAddIPRange}
                disabled={!newIPRange.trim()}
                className="cw-btn-primary"
              >
                添加
              </button>
            </div>

            {editing.ip_ranges.length > 0 && (
              <div className="cw-ip-tags-box" aria-label="已配置的 IP 段列表">
                {editing.ip_ranges.map((ip, idx) => (
                  <span key={`${ip}-${idx}`} className="cw-ip-tag">
                    <span>{ip}</span>
                    <button
                      type="button"
                      onClick={() => handleRemoveIPRange(idx)}
                      className="cw-ip-tag-remove"
                      aria-label={`移除 IP 段 ${ip}`}
                    >
                      ×
                    </button>
                  </span>
                ))}
              </div>
            )}
          </div>
        </div>

        {/* 命令规则主工作区（单层滚动，自带筛选与内联添加） */}
        <div className="cw-rules-section">
          <div className="cw-rules-toolbar">
            <div className="cw-rules-title-group">
              <span className="cw-label">命令规则</span>
              <span className="cw-rules-stats">
                只读 {ruleCounts.readOnly} · 写入 {ruleCounts.write}
              </span>
            </div>

            <div className="cw-rules-controls">
              <div className="cw-filter-group" role="group" aria-label="按权限类型筛选规则">
                <button
                  type="button"
                  className={`cw-filter-btn ${ruleCategoryFilter === 'all' ? 'is-active' : ''}`}
                  onClick={() => setRuleCategoryFilter('all')}
                >
                  全部 {ruleCounts.total}
                </button>
                <button
                  type="button"
                  className={`cw-filter-btn ${ruleCategoryFilter === 'read_only' ? 'is-active' : ''}`}
                  onClick={() => setRuleCategoryFilter('read_only')}
                >
                  只读 {ruleCounts.readOnly}
                </button>
                <button
                  type="button"
                  className={`cw-filter-btn ${ruleCategoryFilter === 'write' ? 'is-active' : ''}`}
                  onClick={() => setRuleCategoryFilter('write')}
                >
                  写入 {ruleCounts.write}
                </button>
              </div>
              <input
                type="text"
                value={ruleSearch}
                onChange={(e) => setRuleSearch(e.target.value)}
                placeholder="筛选命令规则..."
                className="cw-input cw-search-input"
              />
            </div>
          </div>

          {/* 内联添加命令条 */}
          <div className="cw-add-bar">
            <input
              type="text"
              value={newCommand.pattern || ''}
              onChange={(e) => {
                setNewCommand({ ...newCommand, pattern: e.target.value });
                if (patternError) setPatternError('');
              }}
              onKeyDown={(e) => e.key === 'Enter' && handleAddCommand()}
              placeholder="正则表达式，如: ^ls(\s|$)"
              className="cw-input cw-input-mono cw-add-pattern"
            />
            <div className="cw-category-segment" role="group" aria-label="新命令权限类型">
              <button
                type="button"
                className={`cw-category-segment-btn is-readonly ${(newCommand.category || 'read_only') === 'read_only' ? 'is-active' : ''}`}
                aria-pressed={(newCommand.category || 'read_only') === 'read_only'}
                onClick={() => setNewCommand({ ...newCommand, category: 'read_only' })}
              >
                只读
              </button>
              <button
                type="button"
                className={`cw-category-segment-btn is-write ${newCommand.category === 'write' ? 'is-active' : ''}`}
                aria-pressed={newCommand.category === 'write'}
                onClick={() => setNewCommand({ ...newCommand, category: 'write' })}
              >
                写入
              </button>
            </div>
            <input
              type="text"
              value={newCommand.description || ''}
              onChange={(e) => setNewCommand({ ...newCommand, description: e.target.value })}
              onKeyDown={(e) => e.key === 'Enter' && handleAddCommand()}
              placeholder="描述（可选）"
              className="cw-input cw-add-desc"
            />
            <button
              type="button"
              onClick={handleAddCommand}
              disabled={!newCommand.pattern?.trim()}
              className="cw-btn-primary"
            >
              添加命令
            </button>
          </div>
          {patternError && <div className="cw-error-text">{patternError}</div>}

          {/* 宽敞的命令规则列表 */}
          <div className="cw-command-list">
            {filteredCommands.map(({ cmd, index }) => (
              <div key={`${cmd.pattern}-${index}`} className="cw-command-row">
                <code className="cw-command-pattern" title={cmd.pattern}>{cmd.pattern}</code>
                <button
                  type="button"
                  onClick={() => handleToggleCommandCategory(index)}
                  className={`cw-category-toggle ${cmd.category === 'read_only' ? 'is-readonly' : 'is-write'}`}
                  title="点击切换只读 / 写入"
                >
                  {cmd.category === 'read_only' ? '只读' : '写入'}
                </button>
                {cmd.description && (
                  <span className="cw-command-desc" title={cmd.description}>{cmd.description}</span>
                )}
                <button
                  type="button"
                  onClick={() => handleRemoveCommand(index)}
                  className="cw-remove-btn"
                >
                  删除
                </button>
              </div>
            ))}
            {filteredCommands.length === 0 && (
              <div className="cw-empty-list">
                {editing.commands.length === 0 ? '暂无命令规则，可在上方直接添加' : '没有匹配的命令规则'}
              </div>
            )}
          </div>
        </div>

        {/* 操作按钮 */}
        <div className="cw-editor-footer">
          <button type="button" onClick={onCancel} className="cw-btn-secondary">
            取消
          </button>
          <button type="button" onClick={() => onSave(editing)} className="cw-btn-primary">
            保存
          </button>
        </div>
      </div>
    </div>
  );
};

// 主面板样式
const styles: Record<string, React.CSSProperties> = {
  container: {
    display: 'flex',
    flexDirection: 'column',
    gap: '16px',
    padding: '8px 0',
  },
  loading: {
    padding: '40px',
    textAlign: 'center',
    color: colors.textTertiary,
    fontSize: font.lg,
  },
  section: {
    padding: '20px 24px',
    backgroundColor: colors.bgTertiary,
    borderRadius: radius.lg,
    border: `1px solid ${colors.borderPrimary}`,
  },
  sectionHeader: {
    display: 'flex',
    justifyContent: 'space-between',
    alignItems: 'center',
  },
  sectionTitle: {
    color: colors.textPrimary,
    fontSize: font.lg,
    fontWeight: 600,
  },
  sectionDesc: {
    color: colors.textTertiary,
    fontSize: font.sm,
    marginTop: '8px',
  },
  toolbar: {
    display: 'flex',
    justifyContent: 'space-between',
    alignItems: 'center',
  },
  primaryBtn: {
    ...btnPrimary,
  },
  // 输入框样式
  input: {
    flex: 1,
    padding: '8px 12px',
    borderRadius: radius.sm,
    border: `1px solid ${colors.borderPrimary}`,
    backgroundColor: colors.bgSecondary,
    color: colors.textPrimary,
    outline: 'none',
    fontSize: font.base,
  },
  // IP 查询相关样式
  ipQueryDesc: {
    color: colors.textTertiary,
    fontSize: font.sm,
    margin: '8px 0 12px',
  },
  ipQueryRow: {
    display: 'flex',
    alignItems: 'center',
    gap: '8px',
  },
  ipQueryClear: {
    background: 'transparent',
    border: 'none',
    color: colors.textTertiary,
    cursor: 'pointer',
    fontSize: font.lg,
    padding: '0 8px',
  },
  ipQueryError: {
    color: colors.danger,
    fontSize: font.sm,
    marginTop: '8px',
  },
  ipQueryResultBox: {
    marginTop: '12px',
    padding: '12px',
    backgroundColor: colors.bgSecondary,
    borderRadius: radius.sm,
    border: `1px solid ${colors.borderPrimary}`,
  },
  ipQueryCount: {
    color: colors.textTertiary,
    fontSize: font.sm,
    marginBottom: '8px',
  },
  ipQueryEmpty: {
    color: colors.danger,
    fontSize: font.sm,
  },
  ipQueryPolicyItem: {
    display: 'flex',
    justifyContent: 'space-between',
    alignItems: 'center',
    padding: '6px 0',
    borderBottom: `1px solid ${colors.borderPrimary}`,
    fontSize: font.base,
  },
  ipQueryPolicyName: {
    color: colors.textPrimary,
    fontWeight: 500,
  },
  ipQueryPolicyMeta: {
    color: colors.textTertiary,
    fontSize: font.sm,
  },
  editBtn: {
    padding: '4px 10px',
    borderRadius: radius.sm,
    border: `1px solid ${colors.borderPrimary}`,
    backgroundColor: colors.borderPrimary,
    color: colors.textPrimary,
    cursor: 'pointer',
    fontSize: font.sm,
  },
  deleteBtn: {
    padding: '4px 10px',
    borderRadius: radius.sm,
    border: '1px solid var(--danger-border)',
    backgroundColor: 'transparent',
    color: colors.danger,
    cursor: 'pointer',
    fontSize: font.sm,
  },
  // 策略列表样式
  policyList: {
    display: 'flex',
    flexDirection: 'column',
    gap: '8px',
    marginTop: '12px',
  },
  policyItem: {
    border: `1px solid ${colors.borderPrimary}`,
    borderRadius: radius.md,
    overflow: 'hidden',
    backgroundColor: colors.bgSecondary,
  },
  policyHeader: {
    padding: '12px 16px',
    backgroundColor: colors.bgTertiary,
    cursor: 'pointer',
    display: 'flex',
    justifyContent: 'space-between',
    alignItems: 'center',
  },
  policyInfo: {
    display: 'flex',
    flexDirection: 'column',
    gap: '4px',
  },
  policyName: {
    color: colors.textPrimary,
    fontSize: font.base,
    fontWeight: 500,
  },
  policyMeta: {
    color: colors.textTertiary,
    fontSize: font.xs,
  },
  metaSeparator: {
    margin: '0 8px',
  },
  policyActions: {
    display: 'flex',
    gap: '8px',
    alignItems: 'center',
  },
  expandIcon: {
    color: colors.textTertiary,
    fontSize: font.sm,
    marginLeft: '4px',
  },
  policyContent: {
    padding: '16px',
    borderTop: `1px solid ${colors.borderPrimary}`,
    backgroundColor: colors.bgPrimary,
  },
  policyDesc: {
    color: colors.textTertiary,
    fontSize: font.sm,
    marginBottom: '12px',
  },
  commandSection: {
    display: 'flex',
    flexDirection: 'column',
    gap: '8px',
  },
  commandSectionTitle: {
    color: colors.textSecondary,
    fontSize: font.sm,
    fontWeight: 500,
  },
  emptyText: {
    color: colors.textMuted,
    fontSize: font.sm,
    padding: '12px',
    textAlign: 'center',
  },
  commandList: {
    border: `1px solid ${colors.borderPrimary}`,
    borderRadius: radius.sm,
    overflow: 'hidden',
    maxHeight: '200px',
    overflowY: 'auto',
  },
  commandItem: {
    padding: '10px 12px',
    borderBottom: `1px solid ${colors.bgTertiary}`,
    display: 'flex',
    justifyContent: 'space-between',
    alignItems: 'center',
    backgroundColor: colors.bgPrimary,
  },
  commandInfo: {
    display: 'flex',
    alignItems: 'center',
    gap: '8px',
    flex: 1,
    minWidth: 0,
  },
  commandPattern: {
    color: 'var(--accent)',
    fontSize: font.sm,
    fontFamily: 'var(--font-mono)',
  },
  categoryBadge: {
    padding: '2px 6px',
    borderRadius: '3px',
    color: colors.textPrimary,
    fontSize: '10px',
    fontWeight: 500,
    flexShrink: 0,
  },
  commandDesc: {
    color: colors.textTertiary,
    fontSize: font.xs,
    overflow: 'hidden',
    textOverflow: 'ellipsis',
    whiteSpace: 'nowrap',
  },
  // 保存状态样式
  saveStatus: {
    position: 'fixed',
    bottom: '20px',
    right: '20px',
    padding: '8px 16px',
    borderRadius: radius.full,
    fontSize: font.sm,
    fontWeight: 500,
    zIndex: 1000,
    transition: 'opacity 0.3s',
  },
  saveStatusSaving: {
    backgroundColor: 'var(--info-bg-subtle)',
    color: 'var(--accent)',
  },
  saveStatusSaved: {
    backgroundColor: 'var(--success-bg-subtle)',
    color: colors.success,
  },
  saveStatusError: {
    backgroundColor: 'var(--danger-bg-subtle)',
    color: colors.danger,
  },
};

export default CommandWhitelistPanel;
