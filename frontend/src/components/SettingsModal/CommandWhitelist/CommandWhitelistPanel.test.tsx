import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import CommandWhitelistPanel from './CommandWhitelistPanel';

const mockGetCommandWhitelist = vi.fn();
const mockSaveCommandWhitelist = vi.fn();
const mockGetPoliciesForIP = vi.fn();

const sampleConfig = {
  version: '1.0',
  policies: [
    {
      id: 'xlink-deploy',
      name: 'X-Link 部署策略',
      description: 'X-Link 服务端部署到 10.30.64.175 所需的命令',
      ip_ranges: ['10.30.0.0/16', '39.108.107.148/32'],
      commands: [
        { pattern: '^uname(\\s|$)', category: 'read_only' as const, description: '查看系统信息', enabled: true },
        { pattern: '^mkdir\\s', category: 'write' as const, description: '创建目录', enabled: true },
        { pattern: '^systemctl\\s', category: 'write' as const, description: '管理服务', enabled: true },
      ],
    },
  ],
};

describe('CommandWhitelistPanel PolicyEditor', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockGetCommandWhitelist.mockResolvedValue(sampleConfig);
    mockSaveCommandWhitelist.mockResolvedValue(undefined);
    mockGetPoliciesForIP.mockResolvedValue([]);
    window.go = {
      main: {
        App: {
          GetCommandWhitelist: mockGetCommandWhitelist,
          SaveCommandWhitelist: mockSaveCommandWhitelist,
          GetPoliciesForIP: mockGetPoliciesForIP,
        },
      },
    } as any;
  });

  it('opens policy editor with compact header, rule stats, filtering and inline regex validation', async () => {
    render(<CommandWhitelistPanel />);
    const editBtn = await screen.findByRole('button', { name: '编辑' });
    fireEvent.click(editBtn);

    expect(screen.getByRole('dialog', { name: '编辑策略' })).toBeInTheDocument();
    expect(screen.getByText('2 个 IP 段 · 3 条命令规则')).toBeInTheDocument();
    expect(screen.getByText('查看系统信息')).toBeInTheDocument();

    // Filter to write rules only
    fireEvent.click(screen.getByRole('button', { name: '写入 2' }));
    expect(screen.queryByText('^uname(\\s|$)')).not.toBeInTheDocument();
    expect(screen.getByText('^mkdir\\s')).toBeInTheDocument();
    expect(screen.getByText('^systemctl\\s')).toBeInTheDocument();

    // Search within rules
    fireEvent.change(screen.getByPlaceholderText('筛选命令规则...'), { target: { value: 'systemctl' } });
    expect(screen.queryByText('^mkdir\\s')).not.toBeInTheDocument();
    expect(screen.getByText('^systemctl\\s')).toBeInTheDocument();

    // Reset filter and test invalid regex validation
    fireEvent.change(screen.getByPlaceholderText('筛选命令规则...'), { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: '全部 3' }));

    const patternInput = screen.getByPlaceholderText('正则表达式，如: ^ls(\\s|$)');
    fireEvent.change(patternInput, { target: { value: '[unclosed' } });
    fireEvent.click(screen.getByRole('button', { name: '添加命令' }));
    expect(screen.getByText(/正则表达式无效/)).toBeInTheDocument();

    // Valid regex adds rule to top of list
    fireEvent.change(patternInput, { target: { value: '^docker\\s+ps' } });
    fireEvent.change(screen.getByPlaceholderText('描述（可选）'), { target: { value: '查看容器' } });
    fireEvent.click(screen.getByRole('button', { name: '添加命令' }));
    expect(screen.queryByText(/正则表达式无效/)).not.toBeInTheDocument();
    expect(screen.getByText('^docker\\s+ps')).toBeInTheDocument();
    expect(screen.getByText('查看容器')).toBeInTheDocument();
  });

  it('supports toggling rule category inline, segmented new-rule toggle, and batch IP ranges', async () => {
    render(<CommandWhitelistPanel />);
    fireEvent.click(await screen.findByRole('button', { name: '编辑' }));

    // Batch add multiple IP ranges separated by comma / space
    const ipInput = screen.getByPlaceholderText('例如: 192.168.1.0/24，多个可用逗号或空格分隔');
    fireEvent.change(ipInput, { target: { value: '192.168.10.0/24, 172.16.0.0/12 10.30.0.0/16' } });
    fireEvent.click(screen.getByRole('button', { name: '添加' }));
    expect(screen.getByText('192.168.10.0/24')).toBeInTheDocument();
    expect(screen.getByText('172.16.0.0/12')).toBeInTheDocument();
    // Deduplicated count: 2 existing + 2 new = 4
    expect(screen.getByText('IP 段 (4)')).toBeInTheDocument();

    // Remove an existing IP range
    fireEvent.click(screen.getByRole('button', { name: '移除 IP 段 10.30.0.0/16' }));
    expect(screen.queryByText('10.30.0.0/16')).not.toBeInTheDocument();

    // Segmented control for new command category
    const newCatGroup = screen.getByRole('group', { name: '新命令权限类型' });
    const writeSegmentBtn = newCatGroup.querySelector('button.is-write') as HTMLButtonElement;
    fireEvent.click(writeSegmentBtn);
    expect(writeSegmentBtn).toHaveAttribute('aria-pressed', 'true');

    // Toggle category of first rule (^uname) from 只读 -> 写入
    const toggleButtons = screen.getAllByTitle('点击切换只读 / 写入');
    expect(toggleButtons[0]).toHaveTextContent('只读');
    fireEvent.click(toggleButtons[0]);
    expect(toggleButtons[0]).toHaveTextContent('写入');
    expect(screen.getByRole('button', { name: '写入 3' })).toBeInTheDocument();

    // Save closes modal
    fireEvent.click(screen.getByRole('button', { name: '保存' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: '编辑策略' })).not.toBeInTheDocument();
    });
  });
});
