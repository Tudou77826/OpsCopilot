import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import KnowledgeBrowser from './KnowledgeBrowser';

const mockGetKnowledgeTree = vi.fn();
const mockGetKnowledgeScenarioContent = vi.fn();
const mockGetPatchFeedback = vi.fn();
const mockRatePatch = vi.fn();
const mockReportPatchIssue = vi.fn();
const mockUpdatePatchIssueStatus = vi.fn();
const mockCountServiceUsage = vi.fn();

vi.mock('../../../wailsjs/go/main/App', () => ({
    GetKnowledgeTree: (...args: any[]) => mockGetKnowledgeTree(...args),
    GetKnowledgeScenarioContent: (...args: any[]) => mockGetKnowledgeScenarioContent(...args),
    GetPatchFeedback: (...args: any[]) => mockGetPatchFeedback(...args),
    RatePatch: (...args: any[]) => mockRatePatch(...args),
    ReportPatchIssue: (...args: any[]) => mockReportPatchIssue(...args),
    UpdatePatchIssueStatus: (...args: any[]) => mockUpdatePatchIssueStatus(...args),
    CountServiceUsage: (...args: any[]) => mockCountServiceUsage(...args),
}));

const sampleCatalog = {
    version: 1,
    services: [
        {
            name: 'Order Service',
            modules: [
                {
                    name: 'Checkout',
                    scenarios: [
                        {
                            title: '订单提交超时排查指南',
                            file: 'docs/order/checkout.md',
                            lineStart: 1,
                            lineEnd: 40,
                            phenomena: '高峰期提交订单接口 504 超时，数据库连接池耗尽',
                            keywords: ['超时', '连接池', 'MySQL', '慢查询', '锁等待'],
                            components: ['mysql'],
                            type: 'sop',
                        },
                        {
                            title: '库存扣减重复扣款复盘',
                            file: 'docs/order/stock-archive.md',
                            lineStart: 10,
                            lineEnd: 60,
                            phenomena: 'MQ 重复消费导致库存扣减两次',
                            keywords: ['MQ', '幂等'],
                            components: ['kafka'],
                            type: 'archive',
                        },
                    ],
                },
            ],
        },
        {
            name: 'Payment Service',
            modules: [
                {
                    name: 'Gateway',
                    scenarios: [
                        {
                            title: '支付回调验签失败',
                            file: 'docs/payment/gateway.md',
                            lineStart: 1,
                            lineEnd: 30,
                            phenomena: '第三方渠道证书轮换后验签报错',
                            keywords: ['验签', '证书'],
                            components: ['nginx'],
                            type: 'sop',
                        },
                    ],
                },
            ],
        },
    ],
};

describe('KnowledgeBrowser', () => {
    beforeEach(() => {
        vi.clearAllMocks();
        mockGetKnowledgeTree.mockResolvedValue(JSON.stringify(sampleCatalog));
        mockGetKnowledgeScenarioContent.mockResolvedValue(
            JSON.stringify({ success: true, content: '## 排查步骤\n\n1. 检查慢查询日志' }),
        );
        mockGetPatchFeedback.mockResolvedValue(
            JSON.stringify({
                feedback: [
                    {
                        patchId: 'docs/order/checkout.md#L1',
                        user: 'alice',
                        rating: { score: 5, comment: '步骤很清晰', timestamp: '2026-11-01T10:00:00Z' },
                        issues: [
                            {
                                id: 'iss-1',
                                type: 'outdated',
                                priority: 'medium',
                                title: '监控面板链接已更新',
                                description: '需要替换成新 Grafana 地址',
                                reporter: 'bob',
                                status: 'open',
                                timestamp: '2026-11-02T10:00:00Z',
                            },
                        ],
                    },
                ],
            }),
        );
        mockRatePatch.mockResolvedValue(undefined);
        mockReportPatchIssue.mockResolvedValue(undefined);
        mockUpdatePatchIssueStatus.mockResolvedValue(undefined);
        mockCountServiceUsage.mockResolvedValue(undefined);
    });

    it('auto-expands catalog when scenario count <= 20, shows phenomena and trims keywords to 3', async () => {
        render(<KnowledgeBrowser />);

        expect(await screen.findByText('订单提交超时排查指南')).toBeInTheDocument();
        expect(screen.getByText('高峰期提交订单接口 504 超时，数据库连接池耗尽')).toBeInTheDocument();
        expect(screen.getByText('支付回调验签失败')).toBeInTheDocument();

        // Only first 3 keywords rendered, remaining 2 collapsed to "+2"
        expect(screen.getByText('超时')).toBeInTheDocument();
        expect(screen.getByText('连接池')).toBeInTheDocument();
        expect(screen.getByText('MySQL')).toBeInTheDocument();
        expect(screen.queryByText('慢查询')).not.toBeInTheDocument();
        expect(screen.getByText('+2')).toBeInTheDocument();

        // Filter pills show accurate counts
        expect(screen.getByRole('button', { name: /全部\s*3/ })).toHaveAttribute('aria-pressed', 'true');
        expect(screen.getByRole('button', { name: /SOP\s*2/ })).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /归档\s*1/ })).toBeInTheDocument();
    });

    it('filters by doc type and toggles expand/collapse all', async () => {
        render(<KnowledgeBrowser />);
        await screen.findByText('订单提交超时排查指南');

        // Filter to archive only
        fireEvent.click(screen.getByRole('button', { name: /归档\s*1/ }));
        expect(screen.getByText('库存扣减重复扣款复盘')).toBeInTheDocument();
        expect(screen.queryByText('订单提交超时排查指南')).not.toBeInTheDocument();
        expect(screen.queryByText('Payment Service')).not.toBeInTheDocument();

        // Switch back to all and collapse all
        fireEvent.click(screen.getByRole('button', { name: /全部\s*3/ }));
        fireEvent.click(screen.getByRole('button', { name: '收起全部' }));
        expect(screen.queryByText('订单提交超时排查指南')).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: '展开全部' })).toBeInTheDocument();

        // Expand all again
        fireEvent.click(screen.getByRole('button', { name: '展开全部' }));
        expect(screen.getByText('订单提交超时排查指南')).toBeInTheDocument();
    });

    it('searches across scenarios and clears query cleanly', async () => {
        render(<KnowledgeBrowser />);
        await screen.findByText('订单提交超时排查指南');

        const input = screen.getByPlaceholderText('搜索标题、现象、关键词或服务...');
        fireEvent.change(input, { target: { value: '证书' } });

        expect(screen.getByText('1 条匹配')).toBeInTheDocument();
        expect(screen.getByText('支付回调验签失败')).toBeInTheDocument();
        expect(screen.queryByText('订单提交超时排查指南')).not.toBeInTheDocument();

        fireEvent.keyDown(input, { key: 'Enter' });
        expect(mockCountServiceUsage).toHaveBeenCalledWith('gui_knowledge_search');
        expect(mockCountServiceUsage).toHaveBeenCalledWith('gui_knowledge_found');

        fireEvent.click(screen.getByRole('button', { name: '清空搜索' }));
        expect(screen.getByText('订单提交超时排查指南')).toBeInTheDocument();
    });

    it('opens detail view with merged header, segmented tabs, and issue creation', async () => {
        render(<KnowledgeBrowser />);
        const cardTitle = await screen.findByText('订单提交超时排查指南');
        fireEvent.click(cardTitle);

        // Detail content loaded
        expect(await screen.findByText('排查步骤')).toBeInTheDocument();
        expect(screen.getByText('Order Service')).toBeInTheDocument();
        expect(screen.getByText('Checkout')).toBeInTheDocument();

        // Switch to rating tab
        fireEvent.click(screen.getByRole('tab', { name: /评分/ }));
        expect(screen.getByText('步骤很清晰')).toBeInTheDocument();

        // Switch to issues tab & open new issue form
        fireEvent.click(screen.getByRole('tab', { name: /Issue/ }));
        expect(screen.getByText('监控面板链接已更新')).toBeInTheDocument();

        fireEvent.click(screen.getByRole('button', { name: '新建 Issue' }));
        fireEvent.change(screen.getByPlaceholderText('简要描述问题'), { target: { value: '命令参数需要更新' } });
        fireEvent.click(screen.getByRole('button', { name: '提交' }));

        await waitFor(() => {
            expect(mockReportPatchIssue).toHaveBeenCalledWith(
                'docs/order/checkout.md#L1',
                'bug',
                'medium',
                '命令参数需要更新',
                '',
            );
        });
    });

    it('hides duplicate phenomena when title already mirrors phenomena text', async () => {
        const dupCatalog = {
            version: 1,
            services: [
                {
                    name: 'Payment Service',
                    modules: [
                        {
                            name: '支付网关',
                            scenarios: [
                                {
                                    title: '客户端访问服务时频繁收到 HTTP 502 Bad Gateway 错误，导致业务请求失败。',
                                    file: 'docs/payment/502.md',
                                    lineStart: 1,
                                    lineEnd: 20,
                                    phenomena: '客户端访问服务时频繁收到 HTTP 502 Bad Gateway 错误，导致业务请求失败。Nginx 错误日志中记录了大量 upstream timed out',
                                    keywords: ['Nginx', '502 Bad Gateway'],
                                    components: ['nginx'],
                                    type: 'sop',
                                },
                            ],
                        },
                    ],
                },
            ],
        };
        mockGetKnowledgeTree.mockResolvedValue(JSON.stringify(dupCatalog));

        render(<KnowledgeBrowser />);
        expect(await screen.findByText(/客户端访问服务时频繁收到 HTTP 502/)).toBeInTheDocument();
        // Merged single-module header shows both service and module on one row
        expect(screen.getByText('支付网关')).toBeInTheDocument();
        // Phenomena text should not be rendered a second time
        expect(screen.queryByText(/upstream timed out/)).not.toBeInTheDocument();
    });

    it('extracts date suffix from title and strips redundant header blocks in detail markdown', async () => {
        const datedCatalog = {
            version: 1,
            services: [
                {
                    name: 'Order Service',
                    modules: [
                        {
                            name: '订单处理',
                            scenarios: [
                                {
                                    title: '仓库切换后归档验证完成。  - 2026-05-19 排查记录',
                                    file: 'docs/order/tc13.md',
                                    lineStart: 1,
                                    lineEnd: 30,
                                    phenomena: '仓库切换后归档验证完成。额外详细描述',
                                    keywords: ['Git', 'remote URL'],
                                    components: ['git'],
                                    type: 'sop',
                                },
                            ],
                        },
                    ],
                },
            ],
        };
        mockGetKnowledgeTree.mockResolvedValue(JSON.stringify(datedCatalog));
        mockGetKnowledgeScenarioContent.mockResolvedValue(
            JSON.stringify({
                success: true,
                content: [
                    '| 字段 | 值 |',
                    '| --- | --- |',
                    '| 微服务 | Order Service |',
                    '| 模块 | 订单处理 |',
                    '',
                    '### 场景：仓库切换后归档验证完成。 - 2026-05-19 排查记录',
                    '',
                    '- **现象**: 仓库切换后归档验证完成。',
                    '- **关键词**: Git, remote URL',
                    '',
                    '## 问题现象',
                    '',
                    '确认远端地址已更新。',
                ].join('\n'),
            }),
        );

        render(<KnowledgeBrowser />);
        expect(await screen.findByText('仓库切换后归档验证完成。')).toBeInTheDocument();
        expect(screen.getByText('2026-05-19')).toBeInTheDocument();
        expect(screen.queryByText(/额外详细描述/)).not.toBeInTheDocument();

        fireEvent.click(screen.getByText('仓库切换后归档验证完成。'));
        expect(await screen.findByText('确认远端地址已更新。')).toBeInTheDocument();
        // Redundant top table and repeated scene heading stripped
        expect(screen.queryByText('字段')).not.toBeInTheDocument();
        expect(screen.queryByText(/场景：仓库切换/)).not.toBeInTheDocument();
    });

    it('only expands first service when total scenarios exceed 20', async () => {
        const largeCatalog = {
            version: 1,
            services: [
                {
                    name: 'Service A',
                    modules: [
                        {
                            name: 'Mod A',
                            scenarios: Array.from({ length: 15 }, (_, idx) => ({
                                title: `A 场景 ${idx + 1}`,
                                file: `docs/a-${idx}.md`,
                                lineStart: 1,
                                lineEnd: 10,
                                phenomena: '现象 A',
                                keywords: ['k1'],
                                components: [],
                                type: 'sop',
                            })),
                        },
                    ],
                },
                {
                    name: 'Service B',
                    modules: [
                        {
                            name: 'Mod B',
                            scenarios: Array.from({ length: 10 }, (_, idx) => ({
                                title: `B 场景 ${idx + 1}`,
                                file: `docs/b-${idx}.md`,
                                lineStart: 1,
                                lineEnd: 10,
                                phenomena: '现象 B',
                                keywords: ['k2'],
                                components: [],
                                type: 'archive',
                            })),
                        },
                    ],
                },
            ],
        };
        mockGetKnowledgeTree.mockResolvedValue(JSON.stringify(largeCatalog));

        render(<KnowledgeBrowser />);
        expect(await screen.findByText('A 场景 1')).toBeInTheDocument();
        expect(screen.queryByText('B 场景 1')).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: '展开全部' })).toBeInTheDocument();
    });
});
