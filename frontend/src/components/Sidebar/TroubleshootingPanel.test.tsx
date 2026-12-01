import { render, screen, fireEvent } from '@testing-library/react';
import { describe, it, expect, vi, beforeAll, beforeEach } from 'vitest';
import TroubleshootingPanel from './TroubleshootingPanel';

vi.mock('./SessionReviewModal', () => ({
    default: ({ isOpen, onArchive }: { isOpen: boolean, onArchive: (params: any) => void }) => (
        isOpen ? <div data-testid="review-modal"><button onClick={() => onArchive({ conclusion: 'Conclusion', service: 'TestService', module: 'TestModule', targetFile: '' })}>Archive</button></div> : null
    )
}));

// Mock Wails runtime calls
const mockStartSession = vi.fn();
const mockStopSession = vi.fn();
const mockArchiveSession = vi.fn();
const mockAskAI = vi.fn();

window.go = {
    main: {
        App: {
            StartSession: mockStartSession,
            StopSession: mockStopSession,
            ArchiveSession: mockArchiveSession,
            AskAI: mockAskAI,
            PolishRootCause: vi.fn(),
        }
    }
} as any;

describe('TroubleshootingPanel', () => {
    beforeAll(() => {
        Element.prototype.scrollIntoView = vi.fn();
    });

    beforeEach(() => {
        mockStartSession.mockReset();
        mockStopSession.mockReset();
        mockArchiveSession.mockReset();
        mockAskAI.mockReset();
        mockAskAI.mockResolvedValue('');
        window.go = {
            main: { App: {
                StartSession: mockStartSession,
                StopSession: mockStopSession,
                ArchiveSession: mockArchiveSession,
                AskAI: mockAskAI,
                PolishRootCause: vi.fn(),
            } },
        } as any;
    });

    it('renders a minimal troubleshooting trigger with closed-loop flow diagram', () => {
        render(<TroubleshootingPanel activeTerminalTitle="prod-01" />);
        expect(screen.getByText('故障定位')).toBeInTheDocument();
        expect(screen.getByText('prod-01')).toBeInTheDocument();
        expect(screen.getByText('知识库指引')).toBeInTheDocument();
        expect(screen.getByText('辅助定位')).toBeInTheDocument();
        expect(screen.getByText('记录排查动作')).toBeInTheDocument();
        expect(screen.getByText('反哺知识库')).toBeInTheDocument();
        const startBtn = screen.getByRole('button', { name: '开始定位' });
        expect(startBtn).toBeDisabled();
        expect(screen.getByPlaceholderText('描述遇到的现象…')).toBeInTheDocument();
    });

    it('starts investigation and preserves original session bar', async () => {
        const onInvestigationChange = vi.fn();
        render(<TroubleshootingPanel onInvestigationChange={onInvestigationChange} />);

        const input = screen.getByPlaceholderText('描述遇到的现象…');
        fireEvent.change(input, { target: { value: 'CPU high' } });

        const startBtn = screen.getByRole('button', { name: '开始定位' });
        fireEvent.click(startBtn);

        expect(mockStartSession).toHaveBeenCalledWith('CPU high');
        expect(onInvestigationChange).toHaveBeenLastCalledWith({ active: true, topic: 'CPU high' });
        expect(screen.getByText('定位会话')).toBeInTheDocument();
        expect(screen.getByText('整理排查结论')).toBeInTheDocument();
    });

    it('renders structured AI response correctly', async () => {
        // Mock AI response with structured data
        mockAskAI.mockResolvedValue(JSON.stringify({
            steps: ['Check CPU', 'Check Memory'],
            commands: [{ command: 'top', description: 'Show processes' }]
        }));

        render(<TroubleshootingPanel />);

        // Start
        fireEvent.change(screen.getByPlaceholderText('描述遇到的现象…'), { target: { value: 'Issue' } });
        fireEvent.click(screen.getByRole('button', { name: '开始定位' }));

        // Wait for async operations (using findBy which waits)
        expect(await screen.findByText('定位思路')).toBeInTheDocument();
        expect(screen.getByText('Check CPU')).toBeInTheDocument();
        expect(screen.getByText('Check Memory')).toBeInTheDocument();
        expect(screen.getByText('top')).toBeInTheDocument();
    });

    it('handles stop and archive flow', async () => {
        render(<TroubleshootingPanel />);

        // Start first
        fireEvent.change(screen.getByPlaceholderText('描述遇到的现象…'), { target: { value: 'Issue' } });
        fireEvent.click(screen.getByRole('button', { name: '开始定位' }));

        // Click stop
        fireEvent.click(screen.getByText('整理排查结论'));

        // Input root cause (simulating the stop UI flow)
        const rootCauseInput = screen.getByPlaceholderText(/简要补充根本原因/i);
        fireEvent.change(rootCauseInput, { target: { value: 'Bug in code' } });

        // Confirm stop
        fireEvent.click(screen.getByText('继续编辑结论'));

        // Should open review modal
        const archiveBtn = await screen.findByText('Archive'); // In mock modal
        fireEvent.click(archiveBtn);

        expect(mockArchiveSession).toHaveBeenCalled();
    });
});
