import { useCallback, useEffect, useRef, useState } from "react";
import type React from "react";

interface DragState {
  startX: number;
  startY: number;
  lastX: number;
  lastY: number;
  moved: boolean;
}

/**
 * Enables click-and-drag panning on a scrollable topology container (plus window fallback
 * when the container only overflows horizontally), suppressing accidental clicks after a drag.
 */
export function useDragScroll<T extends HTMLElement>(enabled = true) {
  const containerRef = useRef<T | null>(null);
  const dragRef = useRef<DragState | null>(null);
  const suppressClickRef = useRef(false);
  const [isDragging, setIsDragging] = useState(false);

  const onPointerDown = useCallback(
    (e: React.PointerEvent<T>) => {
      if (!enabled) return;
      // Only handle primary (left) or middle mouse button drag; let touch/pen scroll natively.
      if (e.pointerType === "touch" || (e.button !== 0 && e.button !== 1)) return;
      const target = e.target as HTMLElement | null;
      if (target?.closest("button, a, input, textarea, select, [data-no-pan]")) {
        return;
      }

      suppressClickRef.current = false;
      dragRef.current = {
        startX: e.clientX,
        startY: e.clientY,
        lastX: e.clientX,
        lastY: e.clientY,
        moved: false,
      };
    },
    [enabled]
  );

  useEffect(() => {
    const onMove = (e: PointerEvent) => {
      const drag = dragRef.current;
      const el = containerRef.current;
      if (!drag || !el) return;

      const totalDist = Math.hypot(e.clientX - drag.startX, e.clientY - drag.startY);
      if (!drag.moved && totalDist <= 4) {
        return;
      }
      if (!drag.moved) {
        drag.moved = true;
        suppressClickRef.current = true;
        setIsDragging(true);
      }

      const dx = e.clientX - drag.lastX;
      const dy = e.clientY - drag.lastY;
      drag.lastX = e.clientX;
      drag.lastY = e.clientY;

      if (el.scrollWidth > el.clientWidth + 1) {
        el.scrollLeft -= dx;
      }
      if (el.scrollHeight > el.clientHeight + 1) {
        el.scrollTop -= dy;
      } else if (dy !== 0) {
        window.scrollBy(0, -dy);
      }
    };

    const onUp = () => {
      const drag = dragRef.current;
      if (!drag) return;
      dragRef.current = null;
      if (drag.moved) {
        setIsDragging(false);
        window.setTimeout(() => {
          suppressClickRef.current = false;
        }, 0);
      }
    };

    window.addEventListener("pointermove", onMove, { passive: true });
    window.addEventListener("pointerup", onUp);
    window.addEventListener("pointercancel", onUp);
    return () => {
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onUp);
      window.removeEventListener("pointercancel", onUp);
    };
  }, []);

  const onClickCapture = useCallback((e: React.MouseEvent<T>) => {
    if (!suppressClickRef.current) return;
    e.stopPropagation();
    e.preventDefault();
    suppressClickRef.current = false;
  }, []);

  return {
    containerRef,
    isDragging,
    dragHandlers: {
      onPointerDown,
      onClickCapture,
    },
  };
}
