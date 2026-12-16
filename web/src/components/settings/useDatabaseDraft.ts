import { useCallback, useState } from "react";
import { toast } from "sonner";
import type { SQLConnectionTestResult, SQLMigrationSummary } from "../../types/backplane";

export type DBDriver = "local" | "postgres" | "mysql";

export interface DatabaseDraft {
  driver: DBDriver;
  host: string;
  port: number;
  database: string;
  username: string;
  password: string;
  ssl_mode: string;
  table_prefix: string;
  max_open_conns: number;
  max_idle_conns: number;
  conn_max_lifetime_sec: number;
}

/** 数据库连接表单草稿：状态、驱动切换、连接测试与 hydration 全部内聚于此。 */
export function useDatabaseDraft() {
  const [driver, setDriver] = useState<DBDriver>("local");
  const [host, setHost] = useState("127.0.0.1");
  const [port, setPort] = useState(5432);
  const [dbName, setDBName] = useState("backplane");
  const [username, setUsername] = useState("backplane");
  const [password, setPassword] = useState("");
  const [hasPassword, setHasPassword] = useState(false);
  const [sslMode, setSSLMode] = useState("disable");
  const [tablePrefix, setTablePrefix] = useState("bp_");
  const [maxOpen, setMaxOpen] = useState(20);
  const [maxIdle, setMaxIdle] = useState(5);
  const [connLife, setConnLife] = useState(300);

  const [testingDB, setTestingDB] = useState(false);
  const [testResult, setTestResult] = useState<SQLConnectionTestResult | null>(null);
  const [migrateResult, setMigrateResult] = useState<SQLMigrationSummary | null>(null);

  /** 服务端视图回填；密码不回传，始终清空。 */
  const hydrate = useCallback((v: {
    driver: DBDriver;
    host: string;
    port: number;
    database: string;
    username: string;
    has_password: boolean;
    ssl_mode: string;
    table_prefix: string;
    max_open_conns: number;
    max_idle_conns: number;
    conn_max_lifetime_sec: number;
  }) => {
    setDriver(v.driver);
    setHost(v.host);
    setPort(v.port);
    setDBName(v.database);
    setUsername(v.username);
    setHasPassword(v.has_password);
    setPassword("");
    setSSLMode(v.ssl_mode);
    setTablePrefix(v.table_prefix);
    setMaxOpen(v.max_open_conns);
    setMaxIdle(v.max_idle_conns);
    setConnLife(v.conn_max_lifetime_sec);
  }, []);

  const draft = useCallback((): DatabaseDraft => ({
    driver,
    host,
    port,
    database: dbName,
    username,
    password,
    ssl_mode: sslMode,
    table_prefix: tablePrefix,
    max_open_conns: maxOpen,
    max_idle_conns: maxIdle,
    conn_max_lifetime_sec: connLife,
  }), [driver, host, port, dbName, username, password, sslMode, tablePrefix, maxOpen, maxIdle, connLife]);

  const patch = useCallback((p: Partial<DatabaseDraft>) => {
    if (p.driver !== undefined) setDriver(p.driver);
    if (p.host !== undefined) setHost(p.host);
    if (p.port !== undefined) setPort(p.port);
    if (p.database !== undefined) setDBName(p.database);
    if (p.username !== undefined) setUsername(p.username);
    if (p.password !== undefined) setPassword(p.password);
    if (p.ssl_mode !== undefined) setSSLMode(p.ssl_mode);
    if (p.table_prefix !== undefined) setTablePrefix(p.table_prefix);
    if (p.max_open_conns !== undefined) setMaxOpen(p.max_open_conns);
    if (p.max_idle_conns !== undefined) setMaxIdle(p.max_idle_conns);
    if (p.conn_max_lifetime_sec !== undefined) setConnLife(p.conn_max_lifetime_sec);
  }, []);

  const switchDriver = useCallback((next: DBDriver) => {
    setDriver(next);
    setTestResult(null);
    setMigrateResult(null);
    if (next === "postgres") {
      if (port === 3306 || !port) setPort(5432);
      if (sslMode === "false" || !sslMode) setSSLMode("disable");
    } else if (next === "mysql") {
      if (port === 5432 || !port) setPort(3306);
      if (sslMode === "disable" || !sslMode) setSSLMode("false");
    }
  }, [port, sslMode]);

  const testConnection = useCallback(async () => {
    setTestingDB(true);
    setTestResult(null);
    try {
      const res = await fetch("/api/v1/system/db/test", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(draft()),
      });
      const json = await res.json();
      if (!res.ok) throw new Error(json?.error || `HTTP ${res.status}`);
      setTestResult(json as SQLConnectionTestResult);
      toast.success(`数据库连接正常 (${json.latency_ms ?? 0}ms)`);
    } catch (err) {
      toast.error("连接测试失败: " + String(err instanceof Error ? err.message : err));
    } finally {
      setTestingDB(false);
    }
  }, [draft]);

  return {
    driver,
    host,
    port,
    dbName,
    username,
    password,
    hasPassword,
    sslMode,
    tablePrefix,
    maxOpen,
    maxIdle,
    connLife,
    testingDB,
    testResult,
    migrateResult,
    hydrate,
    draft,
    patch,
    switchDriver,
    testConnection,
    setTestResult,
    setMigrateResult,
  };
}

export type DatabaseDraftApi = ReturnType<typeof useDatabaseDraft>;