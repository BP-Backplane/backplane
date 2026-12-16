import { useEffect, useState } from "react";
import { Activity } from "lucide-react";
import { getWsEventTime, subscribeWsEventTime } from "../utils/wsEventTime";

/**
 * WS 连接状态徽标：自带 lastEventTime 局部状态，通过轻量 emitter 接收更新，
 * 高频心跳事件不会触发 App 级重渲染。
 */
export function WsStreamBadge({ connected }: { connected: boolean }) {
  const [lastEventTime, setLastEventTime] = useState<string | null>(() => getWsEventTime());
  useEffect(() => subscribeWsEventTime(setLastEventTime), []);
  return (
    <div className="flex items-center gap-2">
      <span
        className={
          connected
            ? "inline-block h-2 w-2 rounded-full bg-emerald-400 animate-pulse"
            : "inline-block h-2 w-2 rounded-full bg-zinc-500"
        }
      />
      <Activity className={connected ? "h-4 w-4 text-emerald-400" : "h-4 w-4 text-zinc-500"} />
      <span className="hidden sm:inline">
        {connected ? (lastEventTime ? `实时流已连接 · ${lastEventTime}` : "实时流已连接") : "重连中..."}
      </span>
    </div>
  );
}