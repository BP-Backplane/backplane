import { createContext, useCallback, useContext, useEffect, useState, type FormEvent, type ReactNode } from "react";
import { BackplaneLockup } from "./BackplaneLogo";

export type ConsoleRole = "viewer" | "operator" | "admin";
type ConsoleUser = { username: string; role: ConsoleRole };
const ROLE_LABEL: Record<ConsoleRole, string> = { viewer: "只读", operator: "运维", admin: "管理员" };

const ConsoleContext = createContext<{ user: ConsoleUser; clear: () => void } | null>(null);

export function useConsoleRole(): ConsoleRole {
  return useContext(ConsoleContext)?.user.role ?? "admin";
}

async function consoleRequest<T>(path: string, method = "GET", body?: object): Promise<T> {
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

export function ConsoleGate({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<ConsoleUser | null | undefined>(undefined);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const clear = useCallback(() => setUser(null), []);
  const refresh = useCallback(async () => {
    try {
      const response = await fetch("/api/v1/auth/session");
      if (response.status === 401) {
        clear();
      } else if (response.ok) {
        const account: ConsoleUser = await response.json();
        setUser((current) => current?.username === account.username && current.role === account.role ? current : account);
      } else {
        throw new Error(`无法读取登录状态（HTTP ${response.status}）`);
      }
    } catch (failure) {
      setError(String(failure));
    }
  }, [clear]);
  useEffect(() => { void refresh(); }, [refresh]);
  useEffect(() => {
    if (!user) return;
    const timer = window.setInterval(() => void refresh(), 30_000);
    return () => window.clearInterval(timer);
  }, [refresh, user]);

  const login = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    setBusy(true);
    setError("");
    try {
      setUser(await consoleRequest<ConsoleUser>("login", "POST", { username: form.get("username"), password: form.get("password") }));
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
            <label className="block space-y-1 text-sm text-zinc-400">用户名<input name="username" autoComplete="username" className={inputClass} required /></label>
            <label className="block space-y-1 text-sm text-zinc-400">密码<input name="password" type="password" autoComplete="current-password" className={inputClass} required /></label>
            <button disabled={busy} className="bp-btn w-full rounded-lg bg-sky-600 px-3 py-2 text-sm font-medium text-white disabled:opacity-50">{busy ? "正在登录…" : "登录"}</button>
          </form>
        )}
        {error && <p role="alert" className="text-sm text-rose-400">{error}</p>}
      </div>
    </div>
  );
}

export function ConsoleAccountMenu() {
  const session = useContext(ConsoleContext);
  const [open, setOpen] = useState(false);
  if (!session) return null;
  return (
    <>
      <button type="button" onClick={() => setOpen(true)} className={buttonClass}>{session.user.username}</button>
      {open && <ConsoleAccountDialog user={session.user} clear={session.clear} close={() => setOpen(false)} />}
    </>
  );
}

function ConsoleAccountDialog({ user, clear, close }: { user: ConsoleUser; clear: () => void; close: () => void }) {
  const [users, setUsers] = useState<ConsoleUser[]>([]);
  const [edit, setEdit] = useState<ConsoleUser | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const admin = user.role === "admin";
  const loadUsers = useCallback(async () => {
    const result = await consoleRequest<{ users: ConsoleUser[] }>("users");
    setUsers(result.users);
  }, []);
  useEffect(() => {
    if (admin) void loadUsers().catch((failure) => setError(String(failure)));
  }, [admin, loadUsers]);

  const run = async (action: () => Promise<void>) => {
    setError("");
    setBusy(true);
    try {
      await action();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusy(false);
    }
  };

  const changePassword = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    void run(async () => {
      await consoleRequest("password", "POST", { current_password: data.get("current"), password: data.get("password") });
      clear();
    });
  };

  const save = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const form = event.currentTarget;
    const data = new FormData(form);
    const username = edit?.username ?? String(data.get("username"));
    void run(async () => {
      await consoleRequest(edit ? `users/${encodeURIComponent(username)}` : "users", edit ? "PUT" : "POST", {
        username, role: data.get("role"), password: data.get("password"),
      });
      if (username === user.username) {
        clear();
        return;
      }
      form.reset();
      setEdit(null);
      await loadUsers();
    });
  };

  return (
    <div className="fixed inset-0 z-50 grid place-items-center bg-black/70 p-4 backdrop-blur-sm">
      <section role="dialog" aria-modal="true" aria-labelledby="console-account-title" className="max-h-[90vh] w-full max-w-xl space-y-4 overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 text-zinc-200">
        <div className="flex flex-wrap items-center gap-2">
          <h2 id="console-account-title" className="mr-auto text-base font-semibold">{user.username} · {ROLE_LABEL[user.role]}</h2>
          <button type="button" disabled={busy} onClick={() => void run(async () => { await consoleRequest("logout", "POST"); clear(); })} className={buttonClass}>退出登录</button>
          <button type="button" onClick={close} className={buttonClass}>关闭</button>
        </div>
        {error && <p role="alert" className="text-sm text-rose-400">{error}</p>}
        <form onSubmit={changePassword} className="space-y-2 border-t border-zinc-800 pt-3">
          <h3 className="text-sm font-medium">修改密码</h3>
          <div className="grid gap-2 sm:grid-cols-2">
            <input aria-label="当前密码" name="current" type="password" placeholder="当前密码" autoComplete="current-password" className={inputClass} required />
            <input aria-label="新密码" name="password" type="password" placeholder="新密码（至少 12 字节）" autoComplete="new-password" className={inputClass} minLength={12} required />
          </div>
          <button disabled={busy} className={buttonClass}>修改并重新登录</button>
        </form>
        {admin && (
          <div className="space-y-3 border-t border-zinc-800 pt-3">
            <h3 className="text-sm font-medium">控制台账号</h3>
            <ul className="space-y-1">
              {users.map((account) => (
                <li key={account.username} className="flex items-center gap-2 rounded-lg bg-zinc-900 px-2 py-1">
                  <span className="mr-auto text-sm">{account.username} · {ROLE_LABEL[account.role]}</span>
                  <button type="button" disabled={busy} className={buttonClass} onClick={() => setEdit(account)}>编辑</button>
                  {account.username !== user.username && <button type="button" disabled={busy} className={buttonClass} onClick={() => {
                    if (window.confirm(`删除账号 ${account.username}？`)) void run(async () => {
                      await consoleRequest(`users/${encodeURIComponent(account.username)}`, "DELETE");
                      if (edit?.username === account.username) setEdit(null);
                      await loadUsers();
                    });
                  }}>删除</button>}
                </li>
              ))}
            </ul>
            <form key={edit?.username ?? "new"} onSubmit={save} className="space-y-2">
              <input name="username" aria-label="用户名" placeholder="用户名" defaultValue={edit?.username} readOnly={Boolean(edit)} className={inputClass} required />
              <select name="role" aria-label="角色" defaultValue={edit?.role ?? "viewer"} className={inputClass}>
                {Object.entries(ROLE_LABEL).map(([role, label]) => <option key={role} value={role}>{label}</option>)}
              </select>
              <input name="password" aria-label="账号密码" type="password" autoComplete="new-password" minLength={12} placeholder={edit ? "新密码（留空保留现有密码）" : "初始密码（至少 12 字节）"} required={!edit} className={inputClass} />
              <div className="flex justify-end gap-2">
                {edit && <button type="button" disabled={busy} onClick={() => setEdit(null)} className={buttonClass}>取消编辑</button>}
                <button disabled={busy} className={buttonClass}>{edit ? "保存账号" : "创建账号"}</button>
              </div>
            </form>
          </div>
        )}
      </section>
    </div>
  );
}
