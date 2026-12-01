import React, { useState, useEffect, useCallback, useMemo, useRef } from 'react';
import { IconButton } from '@opscopilot/shell-terminal/ui';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import {
    TbSearch,
    TbX,
    TbChevronDown,
    TbChevronRight,
    TbStarFilled,
    TbArrowLeft,
    TbRefresh,
    TbPlus,
} from 'react-icons/tb';
import {
    CountServiceUsage,
    GetKnowledgeTree,
    GetKnowledgeScenarioContent,
    GetPatchFeedback,
    RatePatch,
    ReportPatchIssue,
    UpdatePatchIssueStatus,
} from '../../../wailsjs/go/main/App';
import { KnowledgeTarget } from '../AI';
import './knowledgeBrowser.css';

// --- Types ---

interface ScenarioEntry {
    title: string;
    file: string;
    lineStart: number;
    lineEnd: number;
    phenomena: string;
    keywords: string[];
    components: string[];
    type: string; // "sop" | "archive"
}

interface ModuleEntry {
    name: string;
    scenarios: ScenarioEntry[];
}

interface ServiceEntry {
    name: string;
    modules: ModuleEntry[];
}

interface Catalog {
    version: number;
    services: ServiceEntry[];
}

interface Rating {
    score: number;
    comment: string;
    timestamp: string;
}

interface Issue {
    id: string;
    type: string;       // "bug" | "outdated" | "suggestion"
    priority: string;   // "high" | "medium" | "low"
    title: string;
    description: string;
    reporter: string;
    status: string;     // "open" | "resolved" | "wontfix"
    timestamp: string;
}

interface UserFeedback {
    patchId: string;
    user: string;
    rating?: Rating;
    issues?: Issue[];
}

type ViewMode = 'tree' | 'detail' | 'newIssue';
type DetailTab = 'content' | 'rating' | 'issues';
type DocTypeFilter = 'all' | 'sop' | 'archive';

const AUTO_EXPAND_THRESHOLD = 20;
const MAX_VISIBLE_KEYWORDS = 3;

// --- Helpers ---

const patchIdFromEntry = (entry: ScenarioEntry): string => {
    return `${entry.file}#L${entry.lineStart}`;
};

const isArchiveType = (type: string): boolean => type === 'archive';

const matchesDocFilter = (entry: ScenarioEntry, filter: DocTypeFilter): boolean => {
    if (filter === 'all') return true;
    return filter === 'archive' ? isArchiveType(entry.type) : !isArchiveType(entry.type);
};

const avgRating = (feedbacks: UserFeedback[]): { avg: number; count: number } => {
    let sum = 0;
    let count = 0;
    for (const fb of feedbacks) {
        if (fb.rating && fb.rating.score > 0) {
            sum += fb.rating.score;
            count++;
        }
    }
    return { avg: count > 0 ? sum / count : 0, count };
};

const formatDate = (ts: string): string => {
    if (!ts) return '';
    try {
        const d = new Date(ts);
        return d.toLocaleDateString('zh-CN');
    } catch {
        return ts;
    }
};

const normalizeKnowledgePath = (value: string) => value.replace(/\\/g, '/').replace(/^\.\//, '').toLowerCase();

const computeInitialExpanded = (parsed: Catalog): { services: Set<string>; modules: Set<string> } => {
    const services = new Set<string>();
    const modules = new Set<string>();
    const total = parsed.services.reduce(
        (sum, svc) => sum + svc.modules.reduce((mSum, mod) => mSum + mod.scenarios.length, 0),
        0,
    );

    if (total <= AUTO_EXPAND_THRESHOLD) {
        for (const svc of parsed.services) {
            services.add(svc.name);
            for (const mod of svc.modules) {
                modules.add(`${svc.name}/${mod.name}`);
            }
        }
    } else if (parsed.services.length > 0) {
        const firstSvc = parsed.services[0];
        services.add(firstSvc.name);
        for (const mod of firstSvc.modules) {
            modules.add(`${firstSvc.name}/${mod.name}`);
        }
    }

    return { services, modules };
};

// --- Badge Components ---

const TypeBadge: React.FC<{ type: string }> = ({ type }) => {
    const variant: Record<string, string> = {
        bug: 'is-danger',
        outdated: 'is-warning',
        suggestion: 'is-info',
    };
    const labels: Record<string, string> = {
        bug: '错误',
        outdated: '过时',
        suggestion: '建议',
    };
    return (
        <span className={`kb-status-badge ${variant[type] || 'is-muted'}`}>
            {labels[type] || type}
        </span>
    );
};

const PriorityBadge: React.FC<{ priority: string }> = ({ priority }) => {
    const variant: Record<string, string> = {
        high: 'is-danger',
        medium: 'is-warning',
        low: 'is-muted',
    };
    const labels: Record<string, string> = {
        high: '高',
        medium: '中',
        low: '低',
    };
    return (
        <span className={`kb-status-badge ${variant[priority] || 'is-muted'}`}>
            {labels[priority] || priority}
        </span>
    );
};

const StatusBadge: React.FC<{ status: string }> = ({ status }) => {
    const variant: Record<string, string> = {
        open: 'is-warning',
        resolved: 'is-success',
        wontfix: 'is-muted',
    };
    const labels: Record<string, string> = {
        open: '待处理',
        resolved: '已解决',
        wontfix: '不处理',
    };
    return (
        <span className={`kb-status-badge ${variant[status] || 'is-muted'}`}>
            {labels[status] || status}
        </span>
    );
};

const DocTypeBadge: React.FC<{ type: string }> = ({ type }) => {
    const archive = isArchiveType(type);
    return (
        <span className={`kb-doc-badge ${archive ? 'is-archive' : 'is-sop'}`}>
            {archive ? '归档' : 'SOP'}
        </span>
    );
};

// --- Star Rating Component ---

const StarRating: React.FC<{
    score: number;
    onChange?: (score: number) => void;
    size?: number;
}> = ({ score, onChange, size = 18 }) => {
    const [hover, setHover] = useState(0);
    return (
        <span style={{ display: 'inline-flex', gap: '2px', alignItems: 'center' }}>
            {[1, 2, 3, 4, 5].map(i => (
                <span
                    key={i}
                    style={{
                        cursor: onChange ? 'pointer' : 'default',
                        lineHeight: 1,
                    }}
                    onClick={() => onChange?.(i)}
                    onMouseEnter={() => onChange && setHover(i)}
                    onMouseLeave={() => setHover(0)}
                >
                    {TbStarFilled({
                        size,
                        style: {
                            color: i <= (hover || score) ? 'var(--star-active)' : 'var(--text-disabled)',
                        },
                    })}
                </span>
            ))}
        </span>
    );
};

// --- Scenario Card Component ---

const parseTitleAndDate = (rawTitle: string): { text: string; date?: string } => {
    const cleaned = rawTitle.replace(/\s+/g, ' ').trim();
    const match = cleaned.match(/^(.*?)\s*[-—–]\s*(\d{4}-\d{2}-\d{2})(?:\s*排查记录)?\s*$/);
    if (match && match[1].trim()) {
        return { text: match[1].trim(), date: match[2] };
    }
    return { text: cleaned };
};

const isRedundantPhenomena = (title: string, phenomena?: string): boolean => {
    if (!phenomena) return true;
    const norm = (s: string) => s.replace(/[\s，。、；：！？,.;:!?'"“”‘’()（）\[\]【】\-—…]+/g, '').toLowerCase();
    const nt = norm(parseTitleAndDate(title).text);
    const np = norm(phenomena);
    if (!np) return true;
    if (nt === np) return true;
    // 比较开头片段：当标题本身就是现象原文（或截断版）时，前 12 个有效字符完全一致即可判定重复
    const prefixLen = Math.min(12, nt.length, np.length);
    if (prefixLen >= 8 && nt.slice(0, prefixLen) === np.slice(0, prefixLen)) {
        return true;
    }
    return false;
};

/**
 * 清洗详情页 Markdown 顶部与卡片头部/正文章节重复的索引元数据块：
 * 1) 开头的「字段 / 值（微服务、模块）」表格（已展示在面包屑）
 * 2) 开头的「场景：...」标题及其紧随的「- 现象 / - 关键词 / - 涉及组件」索引列表（若后续已有正文章节）
 */
const cleanScenarioMarkdown = (raw: string): string => {
    let text = raw.replace(/\r\n/g, '\n').trim();
    if (!text) return text;

    // 1. 剥离顶部的 微服务/模块 元数据表
    text = text.replace(
        /^\|\s*字段\s*\|\s*值\s*\|\n\|[\s\-:|]+\|\n(?:\|\s*(?:微服务|模块|服务)\s*\|[^\n]*\n?)+\s*/,
        '',
    );

    // 2. 剥离顶部的「### 场景：...」标题（详情页头部已展示完整标题）
    text = text.replace(/^#{1,4}\s*场景[:：][^\n]*\n+/, '');

    // 3. 若紧随其后是索引列表（现象/关键词/涉及组件），且正文下方已包含「## 关键词 / ## 问题现象 / ## 排查」等章节，则去掉重复索引列表
    const metaListMatch = text.match(/^(?:[-*]\s*\*{0,2}(?:现象|关键词|涉及组件)\*{0,2}[:：][^\n]*\n?)+\n*/);
    if (metaListMatch) {
        const rest = text.slice(metaListMatch[0].length).trim();
        if (/^#{1,4}\s*(?:关键词|问题现象|现象|涉及组件|根因|排查|解决方案|处理步骤)/m.test(rest)) {
            text = rest;
        }
    }

    return text.trim() || raw;
};

const ScenarioCard: React.FC<{
    entry: ScenarioEntry;
    breadcrumb?: { service: string; module: string };
    onOpen: () => void;
}> = ({ entry, breadcrumb, onOpen }) => {
    const keywords = entry.keywords || [];
    const visibleKeywords = keywords.slice(0, MAX_VISIBLE_KEYWORDS);
    const hiddenCount = keywords.length - visibleKeywords.length;
    const archive = isArchiveType(entry.type);
    const { text: displayTitle, date } = parseTitleAndDate(entry.title);
    const showPhenomena = !isRedundantPhenomena(entry.title, entry.phenomena);

    return (
        <div
            role="button"
            tabIndex={0}
            className={`kb-scenario-card ${archive ? 'is-archive' : ''}`}
            onClick={onOpen}
            onKeyDown={e => {
                if (e.key === 'Enter' || e.key === ' ') {
                    e.preventDefault();
                    onOpen();
                }
            }}
        >
            <div className="kb-card-top">
                <span className="kb-card-title" title={entry.title}>
                    {displayTitle}
                </span>
                <DocTypeBadge type={entry.type} />
            </div>

            {breadcrumb && (
                <div className="kb-card-breadcrumb">
                    <span>{breadcrumb.service}</span>
                    <span className="kb-card-breadcrumb-sep">/</span>
                    <span>{breadcrumb.module}</span>
                </div>
            )}

            {showPhenomena && (
                <div className="kb-card-phenomena" title={entry.phenomena}>
                    {entry.phenomena}
                </div>
            )}

            {(visibleKeywords.length > 0 || date) && (
                <div className="kb-keyword-list">
                    {visibleKeywords.map((kw, ki) => (
                        <span key={ki} className="kb-keyword" title={kw}>{kw}</span>
                    ))}
                    {hiddenCount > 0 && (
                        <span className="kb-keyword-more">+{hiddenCount}</span>
                    )}
                    {date && <span className="kb-card-date">{date}</span>}
                </div>
            )}
        </div>
    );
};

// --- Main Component ---

interface KnowledgeBrowserProps {
    target?: KnowledgeTarget | null;
}

const KnowledgeBrowser: React.FC<KnowledgeBrowserProps> = ({ target }) => {
    const [view, setView] = useState<ViewMode>('tree');
    const [detailTab, setDetailTab] = useState<DetailTab>('content');
    const [searchQuery, setSearchQuery] = useState('');
    const [typeFilter, setTypeFilter] = useState<DocTypeFilter>('all');
    const [catalog, setCatalog] = useState<Catalog | null>(null);
    const [loading, setLoading] = useState(false);
    const [error, setError] = useState('');

    // Tree state
    const [expandedServices, setExpandedServices] = useState<Set<string>>(new Set());
    const [expandedModules, setExpandedModules] = useState<Set<string>>(new Set());

    // Detail state
    const [selectedEntry, setSelectedEntry] = useState<ScenarioEntry | null>(null);
    const [selectedService, setSelectedService] = useState('');
    const [selectedModule, setSelectedModule] = useState('');
    const [fileContent, setFileContent] = useState('');
    const [feedbackList, setFeedbackList] = useState<UserFeedback[]>([]);
    const [detailLoading, setDetailLoading] = useState(false);
    const [submitting, setSubmitting] = useState(false);

    // Rating state
    const [myScore, setMyScore] = useState(0);
    const [myComment, setMyComment] = useState('');
    const [ratingSubmitted, setRatingSubmitted] = useState(false);

    // New Issue state
    const [issueType, setIssueType] = useState('bug');
    const [issuePriority, setIssuePriority] = useState('medium');
    const [issueTitle, setIssueTitle] = useState('');
    const [issueDesc, setIssueDesc] = useState('');
    const lastTargetRequestRef = useRef<number | null>(null);

    // Load catalog
    const loadCatalog = useCallback(async () => {
        setLoading(true);
        setError('');
        try {
            const data = await GetKnowledgeTree();
            const parsed = JSON.parse(data) as Catalog;
            setCatalog(parsed);
            const initial = computeInitialExpanded(parsed);
            setExpandedServices(initial.services);
            setExpandedModules(initial.modules);
        } catch (e: any) {
            setError('加载知识库失败: ' + (e.message || e));
        } finally {
            setLoading(false);
        }
    }, []);

    useEffect(() => { loadCatalog(); }, [loadCatalog]);

    // Toggle tree nodes
    const toggleService = (name: string) => {
        setExpandedServices(prev => {
            const next = new Set(prev);
            next.has(name) ? next.delete(name) : next.add(name);
            return next;
        });
    };

    const toggleModule = (key: string) => {
        setExpandedModules(prev => {
            const next = new Set(prev);
            next.has(key) ? next.delete(key) : next.add(key);
            return next;
        });
    };

    // Open detail view
    const openDetail = useCallback(async (entry: ScenarioEntry, service: string, module: string) => {
        setSelectedEntry(entry);
        setSelectedService(service);
        setSelectedModule(module);
        setView('detail');
        setDetailTab('content');
        setMyScore(0);
        setMyComment('');
        setRatingSubmitted(false);
        setDetailLoading(true);

        try {
            const resp = JSON.parse(await GetKnowledgeScenarioContent(entry.file, entry.lineStart, entry.lineEnd));
            if (resp.success) {
                setFileContent(resp.content || '');
            } else {
                setFileContent('加载失败: ' + (resp.error || '未知错误'));
            }
        } catch {
            setFileContent('加载失败');
        }

        const pid = patchIdFromEntry(entry);
        try {
            const resp = JSON.parse(await GetPatchFeedback(pid));
            setFeedbackList(resp.feedback || []);
        } catch {
            setFeedbackList([]);
        }

        setDetailLoading(false);
    }, []);

    useEffect(() => {
        if (!catalog || !target || lastTargetRequestRef.current === target.requestId) return;

        const requestedPath = normalizeKnowledgePath(target.path);
        type CatalogMatch = { entry: ScenarioEntry; service: string; module: string };
        let pathMatch: CatalogMatch | null = null;
        let lineMatch: CatalogMatch | null = null;

        for (const service of catalog.services) {
            for (const module of service.modules) {
                for (const entry of module.scenarios) {
                    const entryPath = normalizeKnowledgePath(entry.file);
                    const sameFile = entryPath === requestedPath
                        || entryPath.endsWith(`/${requestedPath}`)
                        || requestedPath.endsWith(`/${entryPath}`);
                    if (!sameFile) continue;
                    pathMatch ??= { entry, service: service.name, module: module.name };
                    if (target.line && target.line >= entry.lineStart && target.line <= entry.lineEnd) {
                        lineMatch = { entry, service: service.name, module: module.name };
                        break;
                    }
                }
                if (lineMatch) break;
            }
            if (lineMatch) break;
        }

        lastTargetRequestRef.current = target.requestId;
        const match = lineMatch || pathMatch;
        if (match) {
            setError('');
            void openDetail(match.entry, match.service, match.module);
            return;
        }

        const filename = requestedPath.split('/').pop() || target.path;
        setView('tree');
        setSearchQuery(filename);
        setError(`未在目录中定位到来源：${target.path}`);
    }, [catalog, openDetail, target]);

    // Submit rating
    const submitRating = async () => {
        if (myScore < 1 || !selectedEntry || submitting) return;
        setSubmitting(true);
        try {
            const pid = patchIdFromEntry(selectedEntry);
            await RatePatch(pid, myScore, myComment);
            setRatingSubmitted(true);
            const resp = JSON.parse(await GetPatchFeedback(pid));
            setFeedbackList(resp.feedback || []);
        } catch (e: any) {
            setError('评分失败: ' + (e.message || e));
        } finally {
            setSubmitting(false);
        }
    };

    // Submit issue
    const submitIssue = async () => {
        if (!issueTitle.trim() || !selectedEntry || submitting) return;
        setSubmitting(true);
        try {
            const pid = patchIdFromEntry(selectedEntry);
            await ReportPatchIssue(pid, issueType, issuePriority, issueTitle, issueDesc);
            const resp = JSON.parse(await GetPatchFeedback(pid));
            setFeedbackList(resp.feedback || []);
            setView('detail');
            setIssueTitle('');
            setIssueDesc('');
        } catch (e: any) {
            setError('Issue 提交失败: ' + (e.message || e));
        } finally {
            setSubmitting(false);
        }
    };

    // Update issue status
    const updateIssueStatus = async (issueId: string, status: string) => {
        if (!selectedEntry) return;
        try {
            const pid = patchIdFromEntry(selectedEntry);
            await UpdatePatchIssueStatus(pid, issueId, status);
            const resp = JSON.parse(await GetPatchFeedback(pid));
            setFeedbackList(resp.feedback || []);
        } catch (e: any) {
            setError('状态更新失败: ' + (e.message || e));
        }
    };

    // --- Counts & Filtered Tree ---
    const counts = useMemo(() => {
        let all = 0;
        let sop = 0;
        let archive = 0;
        if (catalog) {
            for (const svc of catalog.services) {
                for (const mod of svc.modules) {
                    for (const entry of mod.scenarios) {
                        all++;
                        if (isArchiveType(entry.type)) {
                            archive++;
                        } else {
                            sop++;
                        }
                    }
                }
            }
        }
        return { all, sop, archive };
    }, [catalog]);

    const filteredServices = useMemo(() => {
        if (!catalog) return [];
        const result: ServiceEntry[] = [];
        for (const svc of catalog.services) {
            const modules: ModuleEntry[] = [];
            for (const mod of svc.modules) {
                const scenarios = mod.scenarios.filter(entry => matchesDocFilter(entry, typeFilter));
                if (scenarios.length > 0) {
                    modules.push({ name: mod.name, scenarios });
                }
            }
            if (modules.length > 0) {
                result.push({ name: svc.name, modules });
            }
        }
        return result;
    }, [catalog, typeFilter]);

    const allExpanded = useMemo(() => {
        if (filteredServices.length === 0) return false;
        for (const svc of filteredServices) {
            if (!expandedServices.has(svc.name)) return false;
            if (svc.modules.length > 1) {
                for (const mod of svc.modules) {
                    if (!expandedModules.has(`${svc.name}/${mod.name}`)) return false;
                }
            }
        }
        return true;
    }, [filteredServices, expandedServices, expandedModules]);

    const toggleExpandAll = () => {
        if (allExpanded) {
            setExpandedServices(new Set());
            setExpandedModules(new Set());
        } else {
            const services = new Set<string>();
            const modules = new Set<string>();
            for (const svc of filteredServices) {
                services.add(svc.name);
                for (const mod of svc.modules) {
                    modules.add(`${svc.name}/${mod.name}`);
                }
            }
            setExpandedServices(services);
            setExpandedModules(modules);
        }
    };

    // --- Search filter ---
    const matchesSearch = (entry: ScenarioEntry, serviceName: string, moduleName: string): boolean => {
        if (!searchQuery.trim()) return true;
        const q = searchQuery.toLowerCase();
        return (
            entry.title.toLowerCase().includes(q) ||
            entry.phenomena?.toLowerCase().includes(q) ||
            entry.keywords?.some(kw => kw.toLowerCase().includes(q)) ||
            entry.components?.some(c => c.toLowerCase().includes(q)) ||
            serviceName.toLowerCase().includes(q) ||
            moduleName.toLowerCase().includes(q) ||
            (isArchiveType(entry.type) ? '归档' : 'sop').includes(q)
        );
    };

    const searchResults = useMemo(() => {
        if (!catalog || !searchQuery.trim()) return null;
        const results: { svc: string; mod: string; entry: ScenarioEntry }[] = [];
        for (const svc of catalog.services) {
            for (const mod of svc.modules) {
                for (const entry of mod.scenarios) {
                    if (matchesDocFilter(entry, typeFilter) && matchesSearch(entry, svc.name, mod.name)) {
                        results.push({ svc: svc.name, mod: mod.name, entry });
                    }
                }
            }
        }
        return results;
    }, [searchQuery, catalog, typeFilter]);

    const countSearch = () => {
        if (!searchQuery.trim() || searchResults === null) return;
        void CountServiceUsage('gui_knowledge_search').catch(() => {});
        void CountServiceUsage(searchResults.length ? 'gui_knowledge_found' : 'gui_knowledge_empty').catch(() => {});
    };

    // --- Render: Tree View ---
    const renderTree = () => {
        if (loading) return <div className="kb-empty-state">加载中...</div>;
        if (error && !catalog) {
            return <div className="kb-empty-state" style={{ color: 'var(--severity-danger)' }}>{error}</div>;
        }
        if (!catalog || !catalog.services?.length) {
            return <div className="kb-empty-state">知识库为空，请先归档排查记录</div>;
        }

        const hasQuery = searchQuery.trim().length > 0;
        const filterItems: { key: DocTypeFilter; label: string; count: number }[] = [
            { key: 'all', label: '全部', count: counts.all },
            { key: 'sop', label: 'SOP', count: counts.sop },
            { key: 'archive', label: '归档', count: counts.archive },
        ];

        return (
            <>
                {/* Sticky top toolbar */}
                <div className="kb-toolbar">
                    <div className="kb-search-row">
                        <div className="kb-search-box">
                            <span className="kb-search-icon" aria-hidden="true">
                                {TbSearch({ size: 14 })}
                            </span>
                            <input
                                className="kb-search-input"
                                placeholder="搜索标题、现象、关键词或服务..."
                                value={searchQuery}
                                onChange={e => setSearchQuery(e.target.value)}
                                onKeyDown={e => {
                                    if (e.key === 'Enter' && !e.nativeEvent.isComposing) countSearch();
                                }}
                            />
                            {searchQuery && (
                                <button
                                    type="button"
                                    className="kb-icon-btn"
                                    onClick={() => setSearchQuery('')}
                                    aria-label="清空搜索"
                                    title="清空"
                                >
                                    {TbX({ size: 13 })}
                                </button>
                            )}
                        </div>
                        <button
                            type="button"
                            className="kb-icon-btn kb-refresh-btn"
                            onClick={loadCatalog}
                            aria-label="刷新知识库"
                            title="刷新"
                        >
                            {TbRefresh({ size: 15 })}
                        </button>
                    </div>

                    <div className="kb-filter-row">
                        <div className="kb-filter-pills" role="group" aria-label="文档类型筛选">
                            {filterItems.map(item => (
                                <button
                                    key={item.key}
                                    type="button"
                                    className={`kb-filter-pill ${typeFilter === item.key ? 'is-active' : ''}`}
                                    aria-pressed={typeFilter === item.key}
                                    onClick={() => setTypeFilter(item.key)}
                                >
                                    <span>{item.label}</span>
                                    <span className="kb-filter-pill-count">{item.count}</span>
                                </button>
                            ))}
                        </div>

                        {hasQuery && searchResults ? (
                            <span className="kb-match-summary">{searchResults.length} 条匹配</span>
                        ) : (
                            filteredServices.length > 0 && (
                                <button
                                    type="button"
                                    className="kb-toggle-all-btn"
                                    onClick={toggleExpandAll}
                                >
                                    {allExpanded ? '收起全部' : '展开全部'}
                                </button>
                            )
                        )}
                    </div>
                </div>

                {/* Scrollable list */}
                <div className="kb-list-scroll">
                    {hasQuery && searchResults && (
                        searchResults.length === 0 ? (
                            <div className="kb-empty-state">没有匹配「{searchQuery}」的记录</div>
                        ) : (
                            <div className="kb-card-list">
                                {searchResults.map(({ svc, mod, entry }, idx) => (
                                    <ScenarioCard
                                        key={`${entry.file}-${entry.lineStart}-${idx}`}
                                        entry={entry}
                                        breadcrumb={{ service: svc, module: mod }}
                                        onOpen={() => openDetail(entry, svc, mod)}
                                    />
                                ))}
                            </div>
                        )
                    )}

                    {!hasQuery && filteredServices.length === 0 && (
                        <div className="kb-empty-state">当前筛选条件下暂无知识记录</div>
                    )}

                    {!hasQuery && filteredServices.map(svc => {
                        const svcExpanded = expandedServices.has(svc.name);
                        const svcCount = svc.modules.reduce((sum, m) => sum + m.scenarios.length, 0);
                        const singleModule = svc.modules.length === 1 ? svc.modules[0] : null;
                        return (
                            <div key={svc.name} className="kb-service-group">
                                <div
                                    role="button"
                                    tabIndex={0}
                                    className="kb-service-header"
                                    aria-expanded={svcExpanded}
                                    onClick={() => toggleService(svc.name)}
                                    onKeyDown={e => {
                                        if (e.key === 'Enter' || e.key === ' ') {
                                            e.preventDefault();
                                            toggleService(svc.name);
                                        }
                                    }}
                                >
                                    <span className="kb-chevron">
                                        {svcExpanded ? TbChevronDown({ size: 13 }) : TbChevronRight({ size: 13 })}
                                    </span>
                                    <span className="kb-service-title-wrap" title={singleModule ? `${svc.name} / ${singleModule.name}` : svc.name}>
                                        <span className="kb-service-name">{svc.name}</span>
                                        {singleModule && (
                                            <>
                                                <span className="kb-service-sep">/</span>
                                                <span className="kb-service-submod">{singleModule.name}</span>
                                            </>
                                        )}
                                    </span>
                                    <span className="kb-count-pill">{svcCount}</span>
                                </div>

                                {svcExpanded && singleModule && (
                                    <div className="kb-card-list">
                                        {singleModule.scenarios.map((entry, idx) => (
                                            <ScenarioCard
                                                key={`${entry.file}-${entry.lineStart}-${idx}`}
                                                entry={entry}
                                                onOpen={() => openDetail(entry, svc.name, singleModule.name)}
                                            />
                                        ))}
                                    </div>
                                )}

                                {svcExpanded && !singleModule && svc.modules.map(mod => {
                                    const modKey = `${svc.name}/${mod.name}`;
                                    const modExpanded = expandedModules.has(modKey);
                                    return (
                                        <div key={modKey} className="kb-module-group">
                                            <div
                                                role="button"
                                                tabIndex={0}
                                                className="kb-module-header"
                                                aria-expanded={modExpanded}
                                                onClick={() => toggleModule(modKey)}
                                                onKeyDown={e => {
                                                    if (e.key === 'Enter' || e.key === ' ') {
                                                        e.preventDefault();
                                                        toggleModule(modKey);
                                                    }
                                                }}
                                            >
                                                <span className="kb-chevron">
                                                    {modExpanded ? TbChevronDown({ size: 12 }) : TbChevronRight({ size: 12 })}
                                                </span>
                                                <span className="kb-module-name" title={mod.name}>{mod.name}</span>
                                                <span className="kb-count-pill">{mod.scenarios.length}</span>
                                            </div>

                                            {modExpanded && (
                                                <div className="kb-card-list">
                                                    {mod.scenarios.map((entry, idx) => (
                                                        <ScenarioCard
                                                            key={`${entry.file}-${entry.lineStart}-${idx}`}
                                                            entry={entry}
                                                            onOpen={() => openDetail(entry, svc.name, mod.name)}
                                                        />
                                                    ))}
                                                </div>
                                            )}
                                        </div>
                                    );
                                })}
                            </div>
                        );
                    })}
                </div>
            </>
        );
    };

    // --- Render: Detail View ---
    const renderDetail = () => {
        if (!selectedEntry) return null;

        if (detailLoading) {
            return (
                <div className="kb-detail-container">
                    <div className="kb-empty-state">加载中...</div>
                </div>
            );
        }

        const allFeedback = feedbackList;
        const { avg, count } = avgRating(allFeedback);
        const allIssues = allFeedback.flatMap(fb => fb.issues || []);
        const openCount = allIssues.filter(i => i.status === 'open').length;
        const { text: detailTitleText, date: detailDate } = parseTitleAndDate(selectedEntry.title);
        const displayMarkdown = cleanScenarioMarkdown(fileContent);

        return (
            <div className="kb-detail-container">
                {/* Compact merged header */}
                <div className="kb-detail-header">
                    <div className="kb-detail-nav">
                        <IconButton label="返回知识库" onClick={() => { setView('tree'); setError(''); }}>
                            <TbArrowLeft size={17} />
                        </IconButton>
                        <div className="kb-detail-breadcrumb" title={`${selectedService} / ${selectedModule}`}>
                            <span className="kb-detail-breadcrumb-item">{selectedService}</span>
                            <span className="kb-card-breadcrumb-sep">/</span>
                            <span className="kb-detail-breadcrumb-item">{selectedModule}</span>
                        </div>
                        <div className="kb-detail-badges">
                            {detailDate && <span className="kb-detail-date">{detailDate}</span>}
                            {count > 0 && (
                                <span className="kb-detail-rating-pill" title={`平均评分 ${avg.toFixed(1)}（${count} 人）`}>
                                    {TbStarFilled({ size: 12 })}
                                    {avg.toFixed(1)}
                                </span>
                            )}
                            <DocTypeBadge type={selectedEntry.type} />
                        </div>
                    </div>

                    <h3 className="kb-detail-title" title={selectedEntry.title}>
                        {detailTitleText}
                    </h3>

                    <div className="kb-segmented-tabs" role="tablist" aria-label="知识详情视图">
                        <button
                            type="button"
                            role="tab"
                            aria-selected={detailTab === 'content'}
                            className={`kb-segmented-tab ${detailTab === 'content' ? 'is-active' : ''}`}
                            onClick={() => setDetailTab('content')}
                        >
                            <span>内容</span>
                        </button>
                        <button
                            type="button"
                            role="tab"
                            aria-selected={detailTab === 'rating'}
                            className={`kb-segmented-tab ${detailTab === 'rating' ? 'is-active' : ''}`}
                            onClick={() => setDetailTab('rating')}
                        >
                            <span>评分</span>
                            {count > 0 && <span className="kb-tab-count">{count}</span>}
                        </button>
                        <button
                            type="button"
                            role="tab"
                            aria-selected={detailTab === 'issues'}
                            className={`kb-segmented-tab ${detailTab === 'issues' ? 'is-active' : ''}`}
                            onClick={() => setDetailTab('issues')}
                        >
                            <span>Issue</span>
                            {openCount > 0 && <span className="kb-tab-count">{openCount}</span>}
                        </button>
                    </div>
                </div>

                {/* Tab body */}
                <div className="kb-detail-body">
                    {detailTab === 'content' && (
                        <div className="kb-markdown">
                            <ReactMarkdown remarkPlugins={[remarkGfm]}>
                                {displayMarkdown}
                            </ReactMarkdown>
                        </div>
                    )}

                    {detailTab === 'rating' && (
                        <div className="kb-panel-stack">
                            {count > 0 && (
                                <div className="kb-card-surface">
                                    <div className="kb-rating-overview">
                                        <span className="kb-rating-big">{avg.toFixed(1)}</span>
                                        <span className="kb-rating-outof">/ 5</span>
                                        <StarRating score={Math.round(avg)} size={15} />
                                        <span className="kb-rating-count">{count} 人评分</span>
                                    </div>
                                </div>
                            )}

                            <div className="kb-card-surface">
                                <span className="kb-section-label">为本条知识评分</span>
                                {!ratingSubmitted ? (
                                    <>
                                        <div className="kb-rate-stars-row">
                                            <StarRating score={myScore} onChange={setMyScore} size={20} />
                                            {myScore > 0 && <span className="kb-rate-score-label">{myScore} 分</span>}
                                        </div>
                                        <input
                                            className="kb-input"
                                            placeholder="补充使用评价或改进建议（可选）"
                                            value={myComment}
                                            onChange={e => setMyComment(e.target.value)}
                                        />
                                        <div className="kb-form-actions">
                                            <button
                                                type="button"
                                                className="kb-btn-primary"
                                                disabled={myScore < 1 || submitting}
                                                onClick={submitRating}
                                            >
                                                {submitting ? '提交中...' : '提交评分'}
                                            </button>
                                        </div>
                                    </>
                                ) : (
                                    <div className="kb-success-note">评分已提交，感谢你的反馈</div>
                                )}
                            </div>

                            {allFeedback.some(fb => fb.rating && fb.rating.score > 0) && (
                                <div className="kb-rating-list">
                                    {allFeedback.filter(fb => fb.rating && fb.rating.score > 0).map((fb, i) => (
                                        <div key={i} className="kb-rating-item">
                                            <div className="kb-rating-item-top">
                                                <StarRating score={fb.rating!.score} size={12} />
                                                <span className="kb-rating-user">{fb.user}</span>
                                            </div>
                                            {fb.rating!.comment && (
                                                <div className="kb-rating-comment">{fb.rating!.comment}</div>
                                            )}
                                        </div>
                                    ))}
                                </div>
                            )}
                        </div>
                    )}

                    {detailTab === 'issues' && (
                        <div className="kb-panel-stack">
                            <button
                                type="button"
                                className="kb-btn-outline-accent"
                                onClick={() => setView('newIssue')}
                            >
                                {TbPlus({ size: 14 })}
                                <span>新建 Issue</span>
                            </button>

                            {allIssues.length === 0 ? (
                                <div className="kb-empty-state">暂无 Issue 反馈</div>
                            ) : (
                                allIssues.map((issue, i) => (
                                    <div key={issue.id || i} className="kb-issue-card">
                                        <div className="kb-issue-header">
                                            <TypeBadge type={issue.type} />
                                            <PriorityBadge priority={issue.priority} />
                                            <span className="kb-issue-title">{issue.title}</span>
                                        </div>
                                        {issue.description && (
                                            <div className="kb-issue-desc">{issue.description}</div>
                                        )}
                                        <div className="kb-issue-footer">
                                            <span className="kb-issue-reporter">{issue.reporter}</span>
                                            <span className="kb-issue-date">{formatDate(issue.timestamp)}</span>
                                            <StatusBadge status={issue.status} />
                                            {issue.status === 'open' && (
                                                <button
                                                    type="button"
                                                    className="kb-issue-action"
                                                    onClick={() => updateIssueStatus(issue.id, 'resolved')}
                                                >
                                                    标记解决
                                                </button>
                                            )}
                                        </div>
                                    </div>
                                ))
                            )}
                        </div>
                    )}
                </div>
            </div>
        );
    };

    // --- Render: New Issue Form ---
    const renderNewIssue = () => {
        return (
            <div className="kb-detail-container">
                <div className="kb-detail-header">
                    <div className="kb-detail-nav">
                        <IconButton label="返回知识详情" onClick={() => setView('detail')}>
                            <TbArrowLeft size={17} />
                        </IconButton>
                        <h3 className="kb-detail-title">新建 Issue</h3>
                    </div>
                </div>

                <div className="kb-detail-body">
                    <div className="kb-card-surface">
                        <div className="kb-form-grid">
                            <div className="kb-form-group">
                                <label className="kb-form-label" htmlFor="kb-issue-type">类型</label>
                                <select
                                    id="kb-issue-type"
                                    className="kb-select"
                                    value={issueType}
                                    onChange={e => setIssueType(e.target.value)}
                                >
                                    <option value="bug">错误 - 内容有误</option>
                                    <option value="outdated">过时 - 信息已过时</option>
                                    <option value="suggestion">建议 - 改进建议</option>
                                </select>
                            </div>

                            <div className="kb-form-group">
                                <label className="kb-form-label" htmlFor="kb-issue-priority">优先级</label>
                                <select
                                    id="kb-issue-priority"
                                    className="kb-select"
                                    value={issuePriority}
                                    onChange={e => setIssuePriority(e.target.value)}
                                >
                                    <option value="high">高</option>
                                    <option value="medium">中</option>
                                    <option value="low">低</option>
                                </select>
                            </div>
                        </div>

                        <div className="kb-form-group">
                            <label className="kb-form-label" htmlFor="kb-issue-title">标题 *</label>
                            <input
                                id="kb-issue-title"
                                className="kb-input"
                                value={issueTitle}
                                onChange={e => setIssueTitle(e.target.value)}
                                placeholder="简要描述问题"
                            />
                        </div>

                        <div className="kb-form-group">
                            <label className="kb-form-label" htmlFor="kb-issue-desc">描述</label>
                            <textarea
                                id="kb-issue-desc"
                                className="kb-textarea"
                                value={issueDesc}
                                onChange={e => setIssueDesc(e.target.value)}
                                placeholder="详细描述（可选）"
                                rows={4}
                            />
                        </div>

                        {error && <div className="kb-error-bar" style={{ margin: 0 }}>{error}</div>}

                        <div className="kb-form-actions">
                            <button
                                type="button"
                                className="kb-btn-secondary"
                                onClick={() => setView('detail')}
                            >
                                取消
                            </button>
                            <button
                                type="button"
                                className="kb-btn-primary"
                                disabled={!issueTitle.trim() || submitting}
                                onClick={submitIssue}
                            >
                                {submitting ? '提交中...' : '提交'}
                            </button>
                        </div>
                    </div>
                </div>
            </div>
        );
    };

    return (
        <div className="kb-root">
            {error && view === 'tree' && (
                <div className="kb-error-bar">{error}</div>
            )}
            {view === 'tree' && renderTree()}
            {view === 'detail' && renderDetail()}
            {view === 'newIssue' && renderNewIssue()}
        </div>
    );
};

export default KnowledgeBrowser;
