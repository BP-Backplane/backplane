import { createContext, useCallback, useContext, useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Eye, EyeOff, KeyRound, Loader2, LogOut, UserRound, X } from "lucide-react";
import { toast } from "sonner";
import { BackplaneLockup } from "./BackplaneLogo";
import { isAbortError } from "../utils/api";
import { usePolling } from "../utils/usePolling";

export type ConsoleRole = "viewer" | "operator" | "admin";
export type ConsoleUser = { username: string; role: ConsoleRole };
export const CONSOLE_ROLE_LABEL: Record<ConsoleRole, string> = { viewer: "只读", operator: "运维", admin: "管理员" };
export const CONSOLE_ROLE_ORDER: ConsoleRole[] = ["viewer", "operator", "admin"];

const ConsoleContext = createContext<{ user: ConsoleUser; clear: () => void } | null>(null);

export function useConsoleRole(): ConsoleRole {
  return useContext(ConsoleContext)?.user.role ?? "admin";
}

export function useConsoleUser(): ConsoleUser | null {
  return useContext(ConsoleContext)?.user ?? null;
}

/** 调用当前登录用户的控制台接口；调用方负责捕获错误。 */
export async function consoleRequest<T>(path: string, method = "GET", body?: object): Promise<T> {
  const response = await fetch(`/api/v1/auth/${path}`, {
    method,
    ...(body && { headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }),
  });
  if (response.status === 204) return undefined as T;
  const result = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(result.error || `请求失败（HTTP ${response.status}）`);
  return result as T;
}

const inputClass = "w-full rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-2 text-sm text-zinc-100";
const buttonClass = "bp-btn rounded-lg border border-zinc-700 px-3 py-1.5 text-sm text-zinc-200 hover:border-sky-500 disabled:opacity-50";

const REMEMBER_KEY = "backplane_remember_me";
const USERNAME_KEY = "backplane_last_username";

function readStoredRemember(): boolean {
  try {
    return window.localStorage.getItem(REMEMBER_KEY) === "1";
  } catch {
    return false;
  }
}

function readStoredUsername(): string {
  try {
    return window.localStorage.getItem(USERNAME_KEY) ?? "";
  } catch {
    return "";
  }
}

export function ConsoleGate({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<ConsoleUser | null | undefined>(undefined);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const clear = useCallback(() => setUser(null), []);
  const refresh = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const response = await fetch("/api/v1/auth/session", { signal });
        if (response.status === 401) {
          clear();
        } else if (response.ok) {
          const account: ConsoleUser = await response.json();
          setUser((current) => current?.username === account.username && current.role === account.role ? current : account);
        } else {
          throw new Error(`无法读取登录状态（HTTP ${response.status}）`);
        }
      } catch (failure) {
        if (isAbortError(failure)) return;
        setError(String(failure));
      }
    },
    [clear]
  );
  useEffect(() => { void refresh(); }, [refresh]);
  // 会话保活/失效检测：页面隐藏时也需继续轮询（否则切走期间被登出要回到前台才能感知），
  // 因此显式关闭 pauseWhenHidden。
  usePolling(refresh, { intervalMs: 30_000, enabled: Boolean(user), pauseWhenHidden: false });

  const login = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const remember = form.get("remember") === "on";
    const username = String(form.get("username") ?? "");
    setBusy(true);
    setError("");
    try {
      const account = await consoleRequest<ConsoleUser>("login", "POST", {
        username,
        password: form.get("password"),
        remember,
      });
      try {
        window.localStorage.setItem(REMEMBER_KEY, remember ? "1" : "0");
        if (remember) window.localStorage.setItem(USERNAME_KEY, username);
      } catch {
        // localStorage 不可用时静默降级
      }
      setUser(account);
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  if (user) return <ConsoleContext.Provider value={{ user, clear }}>{children}</ConsoleContext.Provider>;
  return (
    <div className="grid min-h-dvh place-items-center bg-[#101014] p-5">
      <div className="w-full max-w-sm space-y-5 rounded-2xl border border-zinc-800 bg-zinc-900/80 p-6 shadow-xl">
        <BackplaneLockup className="h-8 w-auto" />
        {user === undefined ? (
          <button type="button" onClick={() => void refresh()} className={buttonClass}>{error ? "重新连接" : "正在连接…"}</button>
        ) : (
          <form onSubmit={(event) => void login(event)} className="space-y-3">
            <label className="block space-y-1 text-sm text-zinc-400">用户名<input name="username" defaultValue={readStoredUsername()} autoComplete="username" className={inputClass} required /></label>
            <label className="block space-y-1 text-sm text-zinc-400">密码<input name="password" type="password" autoComplete="current-password" className={inputClass} required /></label>
            <label className="flex items-center gap-2 text-sm text-zinc-400">
              <input type="checkbox" name="remember" defaultChecked={readStoredRemember()} className="h-3.5 w-3.5 rounded border-zinc-600 bg-zinc-950 accent-sky-500" />
              记住我（30 天内免登录）
            </label>
            <button disabled={busy} className="bp-btn w-full rounded-lg bg-sky-600 px-3 py-2 text-sm font-medium text-white disabled:opacity-50">{busy ? "正在登录…" : "登录"}</button>
          </form>
        )}
        {error && <p role="alert" className="text-sm text-rose-400">{error}</p>}
      </div>
    </div>
  );
}

/** 顶栏账号菜单：用户名 + 下拉（修改密码、退出登录）。用户管理已迁移至系统设置「用户与权限」。 */
export function ConsoleAccountMenu() {
  const session = useContext(ConsoleContext);
  const [open, setOpen] = useState(false);
  const [passwordOpen, setPasswordOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const rootRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) setOpen(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [open]);

  if (!session) return null;
  const { user, clear } = session;

  const logout = () => {
    setBusy(true);
    void consoleRequest("logout", "POST")
      .catch(() => undefined)
      .finally(() => {
        setOpen(false);
        clear();
      });
  };

  return (
    <div ref={rootRef} className="relative">
      <button
        type="button"
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((prev) => !prev)}
        className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 px-2.5 py-1.5 text-sm text-zinc-200 hover:border-sky-500"
      >
        <UserRound className="h-3.5 w-3.5 text-zinc-400" />
        <span className="max-w-28 truncate">{user.username}</span>
      </button>
      {open && (
        <div
          role="menu"
          className="absolute right-0 z-50 mt-1.5 w-44 rounded-xl border border-zinc-800/90 bg-[#16161b]/95 p-1 shadow-xl backdrop-blur-md"
        >
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              setOpen(false);
              setPasswordOpen(true);
            }}
            className="flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs text-zinc-300 transition-colors hover:bg-white/[0.06] hover:text-zinc-100"
          >
            <UserRound className="h-3.5 w-3.5 text-zinc-400" />
            修改密码
          </button>
          <button
            type="button"
            role="menuitem"
            disabled={busy}
            onClick={logout}
            className="flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs text-zinc-300 transition-colors hover:bg-white/[0.06] hover:text-zinc-100 disabled:opacity-50"
          >
            <LogOut className="h-3.5 w-3.5 text-zinc-400" />
            退出登录
          </button>
        </div>
      )}
      {passwordOpen && <ChangePasswordDialog close={() => setPasswordOpen(false)} />}
    </div>
  );
}

/** 带标签与可见性切换的密码输入框（label 同时作为表单字段名）。 */
function PasswordInput({ label, autoComplete, minLength = 12, maxLength = 256, autoFocus }: {
  label: string;
  autoComplete: string;
  minLength?: number;
  maxLength?: number;
  autoFocus?: boolean;
}) {
  const [visible, setVisible] = useState(false);
  return (
    <div>
      <label className="mb-1 block text-xs font-medium text-zinc-400">{label}</label>
      <div className="relative">
        <input
          name={label}
          type={visible ? "text" : "password"}
          placeholder={minLength > 1 ? `${minLength} ~ ${maxLength} 字节` : "当前密码"}
          autoComplete={autoComplete}
          minLength={minLength}
          maxLength={maxLength}
          autoFocus={autoFocus}
          className={`${inputClass} pr-10`}
          required
        />
        <button
          type="button"
          tabIndex={-1}
          aria-label={visible ? "隐藏密码" : "显示密码"}
          onClick={() => setVisible((prev) => !prev)}
          className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-1 text-zinc-500 hover:text-zinc-300"
        >
          {visible ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
        </button>
      </div>
    </div>
  );
}

function ChangePasswordDialog({ close }: { close: () => void }) {
  const session = useContext(ConsoleContext);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  if (!session) return null;
  const { clear } = session;
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") close();
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [close]);

  // 顶栏 header 带 backdrop-blur（会成为 fixed 定位的包含块），必须 portal 到 body 才能全屏居中。
  return createPortal(
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        role="dialog"
        aria-modal="true"
        aria-labelledby="console-password-title"
        onSubmit={(event) => {
          event.preventDefault();
          const data = new FormData(event.currentTarget);
          const current = String(data.get("当前密码") ?? "");
          const password = String(data.get("新密码") ?? "");
          const confirm = String(data.get("确认新密码") ?? "");
          if (password !== confirm) {
            setError("两次输入的新密码不一致");
            return;
          }
          setError("");
          setBusy(true);
          void consoleRequest("password", "POST", { current_password: current, password })
            .then(() => {
              toast.success("密码已修改，请重新登录");
              close();
              clear();
            })
            .catch((failure) => setError(failure instanceof Error ? failure.message : String(failure)))
            .finally(() => setBusy(false));
        }}
        className="bp-modal w-full max-w-md rounded-2xl border border-zinc-800 bg-[#141418] p-5 text-zinc-200 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h2 id="console-password-title" className="inline-flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <KeyRound className="h-4 w-4 text-sky-400" />
            修改密码 · {session.user.username}
          </h2>
          <button
            type="button"
            onClick={close}
            aria-label="关闭"
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <p className="mt-1.5 text-xs leading-relaxed text-zinc-500">
          修改成功后当前会话立即失效，需要用新密码重新登录；新密码不能与当前密码相同。
        </p>
        <div className="mt-4 space-y-3">
          <PasswordInput label="当前密码" autoComplete="current-password" minLength={1} autoFocus />
          <PasswordInput label="新密码" autoComplete="new-password" />
          <PasswordInput label="确认新密码" autoComplete="new-password" />
        </div>
        {error && (
          <p role="alert" className="mt-3 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-300">
            {error}
          </p>
        )}
        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={close} className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800">
            取消
          </button>
          <button
            type="submit"
            disabled={busy}
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {busy && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            {busy ? "提交中…" : "修改并重新登录"}
          </button>
        </div>
      </form>
    </div>,
    document.body
  );
}
