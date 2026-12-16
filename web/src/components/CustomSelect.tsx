import { useEffect, useId, useRef, useState } from "react";
import clsx from "clsx";
import { Check, ChevronDown } from "lucide-react";
import { stepHighlightIndex } from "../utils/a11y";

export interface SelectOption {
  value: string;
  label: string;
  sublabel?: string;
}

interface CustomSelectProps {
  value: string;
  options: SelectOption[];
  onChange: (value: string) => void;
  placeholder?: string;
  className?: string;
  menuClassName?: string;
  mono?: boolean;
  ariaLabel?: string;
}

export function CustomSelect({
  value,
  options,
  onChange,
  placeholder = "请选择",
  className,
  menuClassName,
  mono = false,
  ariaLabel,
}: CustomSelectProps) {
  const [open, setOpen] = useState(false);
  const [highlightIdx, setHighlightIdx] = useState(-1);
  const rootRef = useRef<HTMLDivElement | null>(null);
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const listId = useId();

  const selected = options.find((o) => o.value === value);
  const selectedIdx = options.findIndex((o) => o.value === value);

  const closeAndFocusTrigger = () => {
    setOpen(false);
    triggerRef.current?.focus();
  };

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        closeAndFocusTrigger();
      } else if (e.key === "ArrowDown") {
        e.preventDefault();
        setHighlightIdx((prev) => stepHighlightIndex("ArrowDown", prev, options.length));
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        setHighlightIdx((prev) => stepHighlightIndex("ArrowUp", prev, options.length));
      } else if (e.key === "Home") {
        e.preventDefault();
        setHighlightIdx((prev) => stepHighlightIndex("Home", prev, options.length));
      } else if (e.key === "End") {
        e.preventDefault();
        setHighlightIdx((prev) => stepHighlightIndex("End", prev, options.length));
      } else if (e.key === "Enter" && highlightIdx >= 0 && options[highlightIdx]) {
        e.preventDefault();
        onChange(options[highlightIdx].value);
        closeAndFocusTrigger();
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, highlightIdx, options, onChange]);

  const toggleOpen = () => {
    setOpen((prev) => {
      const next = !prev;
      if (next) {
        setHighlightIdx(selectedIdx >= 0 ? selectedIdx : 0);
      }
      return next;
    });
  };

  // 触发按钮聚焦时支持 Enter / Space / Arrow 打开（原生 button 已覆盖 Enter/Space，
  // 这里额外补上下箭头以符合 combobox 习惯）。
  const onTriggerKeyDown = (e: React.KeyboardEvent<HTMLButtonElement>) => {
    if (open) return;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      toggleOpen();
    }
  };

  return (
    <div ref={rootRef} className={clsx("relative inline-block", className)}>
      <button
        ref={triggerRef}
        type="button"
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={open ? listId : undefined}
        onClick={toggleOpen}
        onKeyDown={onTriggerKeyDown}
        className={clsx(
          "bp-btn flex w-full items-center justify-between gap-2 rounded-lg border px-2.5 py-1.5 text-left text-xs transition-colors outline-none",
          mono && "font-mono",
          open
            ? "border-sky-500/50 bg-zinc-900 text-zinc-100"
            : "border-zinc-800 bg-zinc-950/90 text-zinc-200 hover:border-zinc-700 hover:text-zinc-100"
        )}
      >
        <span className="truncate">{selected ? selected.label : placeholder}</span>
        <ChevronDown
          className={clsx(
            "h-3.5 w-3.5 shrink-0 text-zinc-400 transition-transform duration-150",
            open && "rotate-180 text-sky-400"
          )}
        />
      </button>

      {open && (
        <div
          id={listId}
          role="listbox"
          aria-label={ariaLabel}
          aria-activedescendant={
            highlightIdx >= 0 && options[highlightIdx]
              ? `${listId}-opt-${highlightIdx}`
              : undefined
          }
          className={clsx(
            "absolute left-0 z-50 mt-1.5 max-h-60 min-w-full overflow-y-auto rounded-xl border border-zinc-800/90 bg-[#16161b]/95 p-1 shadow-xl backdrop-blur-md",
            menuClassName
          )}
        >
          {options.map((opt, idx) => {
            const isSelected = opt.value === value;
            const isHighlighted = idx === highlightIdx;
            return (
              <div
                key={opt.value}
                id={`${listId}-opt-${idx}`}
                role="option"
                aria-selected={isSelected}
                onMouseDown={(e) => e.preventDefault()}
                onMouseEnter={() => setHighlightIdx(idx)}
                onClick={() => {
                  onChange(opt.value);
                  closeAndFocusTrigger();
                }}
                className={clsx(
                  "flex w-full cursor-pointer items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs transition-colors",
                  mono && "font-mono",
                  isSelected
                    ? "bg-sky-500/15 text-sky-200"
                    : isHighlighted
                      ? "bg-white/[0.06] text-zinc-100"
                      : "text-zinc-300 hover:bg-white/[0.06] hover:text-zinc-100"
                )}
              >
                <span className="min-w-0 truncate">
                  <span>{opt.label}</span>
                  {opt.sublabel && (
                    <span className="ml-1.5 text-xs text-zinc-500">{opt.sublabel}</span>
                  )}
                </span>
                {isSelected && <Check className="h-3.5 w-3.5 shrink-0 text-sky-400" />}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}