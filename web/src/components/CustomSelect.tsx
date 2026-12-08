import { useEffect, useId, useRef, useState } from "react";
import clsx from "clsx";
import { Check, ChevronDown } from "lucide-react";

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
  const listId = useId();

  const selected = options.find((o) => o.value === value);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setOpen(false);
      } else if (e.key === "ArrowDown") {
        e.preventDefault();
        setHighlightIdx((prev) => (prev + 1) % Math.max(1, options.length));
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        setHighlightIdx((prev) => (prev <= 0 ? Math.max(0, options.length - 1) : prev - 1));
      } else if (e.key === "Enter" && highlightIdx >= 0 && options[highlightIdx]) {
        e.preventDefault();
        onChange(options[highlightIdx].value);
        setOpen(false);
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [open, highlightIdx, options, onChange]);

  const toggleOpen = () => {
    setOpen((prev) => {
      const next = !prev;
      if (next) {
        const curIdx = options.findIndex((o) => o.value === value);
        setHighlightIdx(curIdx >= 0 ? curIdx : 0);
      }
      return next;
    });
  };

  return (
    <div ref={rootRef} className={clsx("relative inline-block", className)}>
      <button
        type="button"
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={listId}
        onClick={toggleOpen}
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
          className={clsx(
            "absolute left-0 z-50 mt-1.5 max-h-60 min-w-full overflow-y-auto rounded-xl border border-zinc-800/90 bg-[#16161b]/95 p-1 shadow-xl backdrop-blur-md",
            menuClassName
          )}
        >
          {options.map((opt, idx) => {
            const isSelected = opt.value === value;
            const isHighlighted = idx === highlightIdx;
            return (
              <button
                key={opt.value}
                type="button"
                role="option"
                aria-selected={isSelected}
                onMouseEnter={() => setHighlightIdx(idx)}
                onClick={() => {
                  onChange(opt.value);
                  setOpen(false);
                }}
                className={clsx(
                  "flex w-full items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs transition-colors",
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
                    <span className="ml-1.5 text-[10px] text-zinc-500">{opt.sublabel}</span>
                  )}
                </span>
                {isSelected && <Check className="h-3.5 w-3.5 shrink-0 text-sky-400" />}
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}
