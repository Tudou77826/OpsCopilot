import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import CommandGrid from './CommandGrid';
import type { QuickCommand } from '../ports';

const commands: QuickCommand[] = [
    { id: 'c1', name: '重启服务', content: 'systemctl restart app', group: '默认' },
    { id: 'c2', name: '跟踪日志', content: 'tail -f /var/log/syslog', group: '默认' },
];

const renderGrid = (onBroadcast?: (content: string) => void) => render(
    <CommandGrid
        commands={commands}
        onExecute={vi.fn()}
        onBroadcast={onBroadcast}
        onEdit={vi.fn()}
        onDelete={vi.fn()}
        onAdd={vi.fn()}
        searchQuery=""
        onSearchChange={vi.fn()}
        onReorder={vi.fn()}
    />,
);

describe('CommandGrid context menu broadcast (#76)', () => {
    it('shows 发送广播 first in the card context menu when broadcast is available', () => {
        renderGrid(vi.fn());
        fireEvent.contextMenu(screen.getByTestId('command-card-c1'));
        const menu = screen.getByTestId('command-context-menu');
        const items = Array.from(menu.querySelectorAll('div')).map(d => d.textContent);
        expect(items).toContain('发送广播');
        expect(items).toContain('编辑');
        expect(items).toContain('删除');
        expect(items.indexOf('发送广播')).toBeLessThan(items.indexOf('编辑'));
    });

    it('invokes onBroadcast with the command content and closes the menu', () => {
        const onBroadcast = vi.fn();
        renderGrid(onBroadcast);
        fireEvent.contextMenu(screen.getByTestId('command-card-c2'));
        fireEvent.click(screen.getByText('发送广播'));
        expect(onBroadcast).toHaveBeenCalledWith('tail -f /var/log/syslog', 'c2');
        expect(screen.queryByTestId('command-context-menu')).toBeNull();
    });

    it('hides 发送广播 when the host provides no broadcast capability', () => {
        renderGrid(undefined);
        fireEvent.contextMenu(screen.getByTestId('command-card-c1'));
        expect(screen.queryByText('发送广播')).toBeNull();
        expect(screen.getByText('编辑')).toBeTruthy();
        expect(screen.getByText('删除')).toBeTruthy();
    });
});

describe('CommandGrid toolbar & badges', () => {
    it('cycles density between comfortable, spacious, and compact and persists it', () => {
        localStorage.removeItem('opscopilot-quickcmd-density');
        render(
            <CommandGrid
                commands={commands}
                onExecute={vi.fn()}
                onEdit={vi.fn()}
                onDelete={vi.fn()}
                onAdd={vi.fn()}
                searchQuery=""
                onSearchChange={vi.fn()}
                onReorder={vi.fn()}
            />,
        );
        const btn = screen.getByTestId('command-density-btn');
        const grid = screen.getByTestId('command-grid');
        expect(btn.textContent).toContain('标准');
        expect(grid.getAttribute('data-density')).toBe('comfortable');

        fireEvent.click(btn);
        expect(btn.textContent).toContain('宽松');
        expect(grid.getAttribute('data-density')).toBe('spacious');
        expect(localStorage.getItem('opscopilot-quickcmd-density')).toBe('spacious');

        fireEvent.click(btn);
        expect(btn.textContent).toContain('紧凑');
        expect(grid.getAttribute('data-density')).toBe('compact');
        expect(localStorage.getItem('opscopilot-quickcmd-density')).toBe('compact');
    });

    it('renders clear search button when searchQuery is non-empty', () => {
        const onSearchChange = vi.fn();
        render(
            <CommandGrid
                commands={[commands[0]]}
                onExecute={vi.fn()}
                onEdit={vi.fn()}
                onDelete={vi.fn()}
                onAdd={vi.fn()}
                searchQuery="重启"
                onSearchChange={onSearchChange}
                onReorder={vi.fn()}
            />,
        );
        fireEvent.click(screen.getByLabelText('清空搜索'));
        expect(onSearchChange).toHaveBeenCalledWith('');
    });

    it('renders a terminal icon on each command card and a variable indicator when useVariables is true', () => {
        const varCmds: QuickCommand[] = [
            { id: 'v1', name: '部署服务', content: 'deploy {{env}}', group: '默认', useVariables: true },
        ];
        render(
            <CommandGrid
                commands={varCmds}
                onExecute={vi.fn()}
                onEdit={vi.fn()}
                onDelete={vi.fn()}
                onAdd={vi.fn()}
                searchQuery=""
                onSearchChange={vi.fn()}
                onReorder={vi.fn()}
            />,
        );
        expect(screen.getByTestId('command-card-v1').querySelector('svg')).toBeTruthy();
        expect(screen.getByTitle('含变量模板')).toBeTruthy();
    });
});
