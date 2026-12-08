import clsx from "clsx";

interface BackplaneMarkProps {
  className?: string;
}

/**
 * Bus Matrix (03) brand mark:
 * Left vertical backplane spine + 5 docked cluster nodes forming an abstract "B".
 */
export function BackplaneMark({ className = "h-6 w-6" }: BackplaneMarkProps) {
  return (
    <svg
      viewBox="0 0 32 32"
      fill="none"
      aria-hidden="true"
      className={clsx("shrink-0", className)}
    >
      <rect x="5.5" y="5" width="5" height="22" rx="2.5" fill="#f4f4f5" />
      <rect x="13.5" y="5" width="5" height="5" rx="1.6" fill="#f4f4f5" fillOpacity="0.92" />
      <rect x="13.5" y="13.5" width="5" height="5" rx="1.6" fill="#f4f4f5" fillOpacity="0.92" />
      <rect x="13.5" y="22" width="5" height="5" rx="1.6" fill="#f4f4f5" fillOpacity="0.92" />
      <rect x="21.5" y="9.25" width="5" height="5" rx="1.6" fill="#38bdf8" />
      <rect x="21.5" y="17.75" width="5" height="5" rx="1.6" fill="#6366f1" />
    </svg>
  );
}

interface BackplaneWordmarkProps {
  className?: string;
}

/**
 * Dual-tone breathing wordmark (A):
 * Crisp bold white "Back" paired with cool sky-to-indigo gradient "plane".
 */
export function BackplaneWordmark({ className = "text-[16px]" }: BackplaneWordmarkProps) {
  return (
    <span
      className={clsx(
        "inline-flex items-baseline leading-none tracking-[-0.035em] select-none",
        className
      )}
    >
      <span className="font-bold text-zinc-100">Back</span>
      <span className="bg-gradient-to-br from-sky-300 via-blue-400 to-indigo-400 bg-clip-text font-normal text-transparent">
        plane
      </span>
    </span>
  );
}
