import React, { useCallback, useEffect, useRef, useState } from 'react';
import type { CompanionHost } from '../../companion/types';
import type { CompanionAction } from '../../companion/content';
import { subscribeCompanionSignals } from '../../companion/signals';
import { useCompanion } from './useCompanion';
import { PixelSprite } from './PixelSprite';
import './floatingCompanion.css';

const STORAGE_KEY = 'opscopilot.companion.floating.v1';
const PET_SIZE = 96;
const MARGIN = 12;
const IDLE_SLEEP_MS = 180_000;
const WALK_SPEED_PX_PER_SEC = 44;
const ROAM_HOME_RADIUS = 120;
/** Species whose un-mirrored walk/idle artwork naturally faces left. */
const DEFAULT_FACES_LEFT = new Set(['moss', 'bolt', 'tide', 'sage']);

interface FloatingPrefs {
  x?: number;
  y?: number;
  roaming: boolean;
}

const GREET_LINES = [
  '我在旁边陪着你呢，有需要随时叫我～',
  '摸头收到！服务器稳稳的✨',
  '刚巡检了一圈，一切正常～',
  '别急，遇到报错我们一起一步步排查。',
];

function readPrefs(): FloatingPrefs {
  try {
    const raw = JSON.parse(localStorage.getItem(STORAGE_KEY) || 'null');
    return {
      x: typeof raw?.x === 'number' && Number.isFinite(raw.x) ? raw.x : undefined,
      y: typeof raw?.y === 'number' && Number.isFinite(raw.y) ? raw.y : undefined,
      roaming: raw?.roaming !== false,
    };
  } catch {
    return { roaming: true };
  }
}

function clampPos(x: number, y: number) {
  const maxX = Math.max(MARGIN, window.innerWidth - PET_SIZE - 52);
  const maxY = Math.max(MARGIN, window.innerHeight - PET_SIZE - 26);
  return {
    x: Math.round(Math.max(MARGIN, Math.min(maxX, x))),
    y: Math.round(Math.max(MARGIN, Math.min(maxY, y))),
  };
}

function defaultPos() {
  return clampPos(window.innerWidth - PET_SIZE - 68, window.innerHeight - PET_SIZE - 30);
}

export function FloatingCompanion({
  host,
  enabled,
  docked,
  onDockedChange,
  onOpenChat,
  onManage,
}: {
  host: CompanionHost;
  enabled: boolean;
  docked: boolean;
  onDockedChange(docked: boolean): void;
  onOpenChat(): void;
  onManage(): void;
}) {
  const { snapshot } = useCompanion(host);
  const pet = snapshot?.pet;
  const hasPet = Boolean(pet);

  const [prefs, setPrefs] = useState<FloatingPrefs>(readPrefs);
  const [pos, setPos] = useState<{ x: number; y: number }>(() => {
    const saved = readPrefs();
    return saved.x !== undefined && saved.y !== undefined ? clampPos(saved.x, saved.y) : defaultPos();
  });
  const [action, setAction] = useState<CompanionAction>('idle');
  const [facingLeft, setFacingLeft] = useState(false);
  const [dragging, setDragging] = useState(false);
  const [jelly, setJelly] = useState(false);
  const [alerting, setAlerting] = useState(false);
  const [bubble, setBubble] = useState<{ text: string; tone?: 'normal' | 'alert' } | null>(null);
  const [fxList, setFxList] = useState<Array<{ id: number; char: string; dx: number }>>([]);
  const [menu, setMenu] = useState<{ x: number; y: number } | null>(null);

  const posRef = useRef(pos);
  posRef.current = pos;
  const homeXRef = useRef(pos.x);
  const actionRef = useRef(action);
  actionRef.current = action;
  const draggingRef = useRef(false);
  const thinkingRef = useRef(false);
  const manualSleepRef = useRef(false);
  const walkRafRef = useRef<number | null>(null);
  const bubbleTimerRef = useRef<ReturnType<typeof setTimeout>>();
  const actionTimerRef = useRef<ReturnType<typeof setTimeout>>();
  const jellyTimerRef = useRef<ReturnType<typeof setTimeout>>();
  const idleSleepTimerRef = useRef<ReturnType<typeof setTimeout>>();
  const roamTimerRef = useRef<ReturnType<typeof setTimeout>>();
  const greetIdxRef = useRef(0);
  const fxIdRef = useRef(0);
  const dragStateRef = useRef<{
    pointerId: number;
    startX: number;
    startY: number;
    origX: number;
    origY: number;
    moved: boolean;
  } | null>(null);

  const stopWalk = useCallback(() => {
    if (walkRafRef.current !== null) {
      cancelAnimationFrame(walkRafRef.current);
      walkRafRef.current = null;
    }
  }, []);

  const showBubble = useCallback((text: string, durationMs = 3400, tone: 'normal' | 'alert' = 'normal') => {
    clearTimeout(bubbleTimerRef.current);
    setBubble({ text, tone });
    bubbleTimerRef.current = setTimeout(() => setBubble(null), durationMs);
  }, []);

  const triggerJelly = useCallback((withParticles = false) => {
    clearTimeout(jellyTimerRef.current);
    setJelly(false);
    requestAnimationFrame(() => setJelly(true));
    jellyTimerRef.current = setTimeout(() => setJelly(false), 500);
    if (withParticles) {
      const batch = [
        { id: ++fxIdRef.current, char: '♥', dx: -16 },
        { id: ++fxIdRef.current, char: '✦', dx: 14 },
      ];
      setFxList(prev => [...prev.slice(-4), ...batch]);
      setTimeout(() => {
        setFxList(prev => prev.filter(item => !batch.some(b => b.id === item.id)));
      }, 900);
    }
  }, []);

  const resetIdleSleepTimer = useCallback(() => {
    clearTimeout(idleSleepTimerRef.current);
    if (manualSleepRef.current || thinkingRef.current) return;
    idleSleepTimerRef.current = setTimeout(() => {
      if (!draggingRef.current && !thinkingRef.current) {
        stopWalk();
        setAction('sleep');
      }
    }, IDLE_SLEEP_MS);
  }, [stopWalk]);

  const startWalkStroll = useCallback(() => {
    stopWalk();
    clearTimeout(actionTimerRef.current);
    manualSleepRef.current = false;
    const minX = Math.max(MARGIN + 16, homeXRef.current - ROAM_HOME_RADIUS);
    const maxX = Math.max(minX, Math.min(window.innerWidth - PET_SIZE - 64, homeXRef.current + ROAM_HOME_RADIUS));
    const currentX = posRef.current.x;
    const distance = 50 + Math.random() * 60;
    const preferRight = currentX < (minX + maxX) / 2 ? Math.random() < 0.78 : Math.random() < 0.22;
    const targetX = Math.round(Math.max(minX, Math.min(maxX, currentX + (preferRight ? distance : -distance))));
    const dx = targetX - currentX;
    if (Math.abs(dx) < 24) {
      setAction('look');
      actionTimerRef.current = setTimeout(() => setAction('idle'), 4500);
      return;
    }
    setFacingLeft(dx < 0);
    setAction('walk');
    const duration = (Math.abs(dx) / WALK_SPEED_PX_PER_SEC) * 1000;
    const startTime = performance.now();
    const startX = currentX;
    const step = (now: number) => {
      if (draggingRef.current || thinkingRef.current) {
        walkRafRef.current = null;
        return;
      }
      const t = Math.min(1, (now - startTime) / duration);
      const eased = t < 0.5 ? 2 * t * t : 1 - Math.pow(-2 * t + 2, 2) / 2;
      setPos(prev => ({ ...prev, x: Math.round(startX + dx * eased) }));
      if (t < 1) {
        walkRafRef.current = requestAnimationFrame(step);
      } else {
        walkRafRef.current = null;
        setAction('idle');
      }
    };
    walkRafRef.current = requestAnimationFrame(step);
  }, [stopWalk]);

  useEffect(() => {
    if (dragging || action === 'walk') return;
    try {
      localStorage.setItem(STORAGE_KEY, JSON.stringify({ ...prefs, x: pos.x, y: pos.y }));
    } catch {
      /* ignore restricted storage */
    }
  }, [prefs, pos, dragging, action]);

  useEffect(() => {
    const onResize = () => setPos(prev => clampPos(prev.x, prev.y));
    window.addEventListener('resize', onResize);
    return () => window.removeEventListener('resize', onResize);
  }, []);

  useEffect(() => {
    if (!menu) return;
    const close = () => setMenu(null);
    const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') setMenu(null); };
    window.addEventListener('pointerdown', close);
    window.addEventListener('keydown', onKey);
    return () => {
      window.removeEventListener('pointerdown', close);
      window.removeEventListener('keydown', onKey);
    };
  }, [menu]);

  useEffect(() => {
    if (!enabled) return;
    return subscribeCompanionSignals(signal => {
      manualSleepRef.current = false;
      stopWalk();
      clearTimeout(actionTimerRef.current);
      if (signal.type === 'thinking') {
        thinkingRef.current = true;
        setAction('look');
        if (signal.text) showBubble(signal.text, 4500);
      } else if (signal.type === 'happy') {
        thinkingRef.current = false;
        setAction('happy');
        triggerJelly(true);
        if (signal.text) showBubble(signal.text, 4000);
        actionTimerRef.current = setTimeout(() => {
          setAction('idle');
          resetIdleSleepTimer();
        }, signal.durationMs ?? 3800);
      } else if (signal.type === 'alert') {
        thinkingRef.current = false;
        setAlerting(true);
        setTimeout(() => setAlerting(false), 460);
        setAction('look');
        if (signal.text) showBubble(signal.text, signal.durationMs ?? 5200, 'alert');
        actionTimerRef.current = setTimeout(() => {
          setAction('idle');
          resetIdleSleepTimer();
        }, 4200);
      } else if (signal.type === 'idle') {
        thinkingRef.current = false;
        setAction('idle');
        resetIdleSleepTimer();
      }
    });
  }, [enabled, stopWalk, showBubble, triggerJelly, resetIdleSleepTimer]);

  useEffect(() => {
    if (!enabled || !hasPet || docked || dragging || thinkingRef.current || manualSleepRef.current || action !== 'idle') {
      return;
    }
    const reduced = typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (reduced) return;

    const delay = 16_000 + Math.random() * 14_000;
    roamTimerRef.current = setTimeout(() => {
      if (draggingRef.current || thinkingRef.current || manualSleepRef.current || actionRef.current !== 'idle') return;
      const roll = Math.random();
      if (prefs.roaming && roll < 0.65) {
        startWalkStroll();
      } else if (roll < 0.85) {
        setAction('look');
        actionTimerRef.current = setTimeout(() => setAction('idle'), 4800);
      } else {
        setAction('happy');
        actionTimerRef.current = setTimeout(() => setAction('idle'), 3600);
      }
    }, delay);

    return () => clearTimeout(roamTimerRef.current);
  }, [enabled, hasPet, docked, prefs.roaming, dragging, action, startWalkStroll]);

  useEffect(() => {
    if (!enabled || !hasPet || docked) return;
    resetIdleSleepTimer();
    const wakeOrReset = () => resetIdleSleepTimer();
    window.addEventListener('keydown', wakeOrReset, { passive: true });
    return () => {
      clearTimeout(idleSleepTimerRef.current);
      window.removeEventListener('keydown', wakeOrReset);
    };
  }, [enabled, hasPet, docked, resetIdleSleepTimer]);

  useEffect(() => () => {
    stopWalk();
    clearTimeout(bubbleTimerRef.current);
    clearTimeout(actionTimerRef.current);
    clearTimeout(jellyTimerRef.current);
    clearTimeout(idleSleepTimerRef.current);
    clearTimeout(roamTimerRef.current);
  }, [stopWalk]);

  if (!enabled || !pet || docked) return null;

  function handlePointerDown(e: React.PointerEvent<HTMLDivElement>) {
    if (e.button !== 0) return;
    setMenu(null);
    e.currentTarget.setPointerCapture(e.pointerId);
    dragStateRef.current = {
      pointerId: e.pointerId,
      startX: e.clientX,
      startY: e.clientY,
      origX: posRef.current.x,
      origY: posRef.current.y,
      moved: false,
    };
  }

  function handlePointerMove(e: React.PointerEvent<HTMLDivElement>) {
    const drag = dragStateRef.current;
    if (!drag || drag.pointerId !== e.pointerId) return;
    const dx = e.clientX - drag.startX;
    const dy = e.clientY - drag.startY;
    if (!drag.moved && Math.hypot(dx, dy) > 5) {
      drag.moved = true;
      draggingRef.current = true;
      setDragging(true);
      stopWalk();
      clearTimeout(actionTimerRef.current);
      manualSleepRef.current = false;
      setAction('idle');
    }
    if (drag.moved) {
      setPos(clampPos(drag.origX + dx, drag.origY + dy));
    }
  }

  function handlePointerUp(e: React.PointerEvent<HTMLDivElement>) {
    const drag = dragStateRef.current;
    if (!drag || drag.pointerId !== e.pointerId) return;
    dragStateRef.current = null;
    if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId);
    }
    if (drag.moved) {
      draggingRef.current = false;
      setDragging(false);
      homeXRef.current = posRef.current.x;
      triggerJelly(false);
      resetIdleSleepTimer();
      return;
    }
    manualSleepRef.current = false;
    stopWalk();
    clearTimeout(actionTimerRef.current);
    triggerJelly(true);
    setAction('happy');
    const line = GREET_LINES[greetIdxRef.current++ % GREET_LINES.length];
    showBubble(line, 3400);
    actionTimerRef.current = setTimeout(() => {
      setAction(thinkingRef.current ? 'look' : 'idle');
      resetIdleSleepTimer();
    }, 3200);
  }

  function handleContextMenu(e: React.MouseEvent<HTMLDivElement>) {
    e.preventDefault();
    const menuW = 168;
    const menuH = 148;
    const x = Math.min(window.innerWidth - menuW - 8, Math.max(8, e.clientX));
    const y = Math.min(window.innerHeight - menuH - 8, Math.max(8, e.clientY - menuH));
    setMenu({ x, y });
  }

  return (
    <div className="oc-floating-layer" aria-label="桌面悬浮伙伴">
      <div
        className={`oc-floating-pet${jelly ? ' oc-companion-jelly' : ''}`}
        style={{ transform: `translate3d(${pos.x}px, ${pos.y}px, 0)` }}
        data-dragging={dragging}
        data-alert={alerting}
        data-action={action}
        data-facing={facingLeft ? 'left' : 'right'}
        role="button"
        tabIndex={0}
        aria-label={`${pet.name}（单击摸头 · 拖动移动 · 右键更多）`}
        title={`${pet.name} · 单击摸头 / 拖动移动 / 右键菜单`}
        onPointerDown={handlePointerDown}
        onPointerMove={handlePointerMove}
        onPointerUp={handlePointerUp}
        onContextMenu={handleContextMenu}
      >
        {bubble && (
          <div
            className="oc-floating-bubble"
            data-tone={bubble.tone ?? 'normal'}
            onClick={e => {
              e.stopPropagation();
              setBubble(null);
            }}
          >
            {bubble.text}
          </div>
        )}
        {action === 'sleep' && <span className="oc-floating-zzz" aria-hidden="true">zZz</span>}
        {fxList.map(fx => (
          <span
            key={fx.id}
            className="oc-floating-fx"
            style={{ marginLeft: `${fx.dx}px` }}
            aria-hidden="true"
          >
            {fx.char}
          </span>
        ))}
        <div className="oc-floating-pet-body">
          <div className="oc-floating-pet-shadow" />
          <PixelSprite
            species={pet.speciesId}
            stage="child"
            palette={pet.paletteId}
            name={pet.name}
            action={action}
            scale={2}
            displayScale={1}
            animate={!dragging}
            mirror={DEFAULT_FACES_LEFT.has(pet.speciesId) ? !facingLeft : facingLeft}
          />
        </div>
      </div>

      {menu && (
        <div
          className="oc-floating-menu"
          style={{ left: `${menu.x}px`, top: `${menu.y}px` }}
          role="menu"
          onPointerDown={e => e.stopPropagation()}
        >
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              setMenu(null);
              startWalkStroll();
            }}
          >
            <span>让它溜达一圈</span>
          </button>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              setMenu(null);
              setPrefs(prev => ({ ...prev, roaming: !prev.roaming }));
              if (prefs.roaming) { stopWalk(); setAction('idle'); }
            }}
          >
            <span>自由漫步</span>
            <span>{prefs.roaming ? '开' : '关'}</span>
          </button>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              setMenu(null);
              stopWalk();
              clearTimeout(actionTimerRef.current);
              if (action === 'sleep') {
                manualSleepRef.current = false;
                setAction('idle');
                showBubble('早安，我醒啦～', 2400);
                resetIdleSleepTimer();
              } else {
                manualSleepRef.current = true;
                setAction('sleep');
              }
            }}
          >
            <span>{action === 'sleep' ? '叫醒它' : '让它打个盹'}</span>
          </button>
          <hr />
          <button type="button" role="menuitem" onClick={() => { setMenu(null); onManage(); }}>
            <span>伙伴档案与奖章</span>
          </button>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              setMenu(null);
              stopWalk();
              onDockedChange(true);
            }}
          >
            <span>收起到侧边栏</span>
          </button>
        </div>
      )}
    </div>
  );
}
