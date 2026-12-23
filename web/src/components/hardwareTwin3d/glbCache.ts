// HardwareTwin3D 的 GLB 资源 ArrayBuffer 缓存（从 HardwareTwin3D.tsx 拆出）。

const glbBufferCache = new Map<string, Promise<ArrayBuffer>>();

export function fetchGlbArrayBuffer(url: string): Promise<ArrayBuffer> {
  const cached = glbBufferCache.get(url);
  if (cached) return cached;
  const pending = fetch(url).then((res) => {
    if (!res.ok) {
      throw new Error(`HTTP ${res.status}`);
    }
    return res.arrayBuffer();
  });
  pending.catch(() => {
    glbBufferCache.delete(url);
  });
  glbBufferCache.set(url, pending);
  return pending;
}

/** 蓝图库同步后由调用方清空缓存，确保新资源立即生效。 */
export function clearGlbBufferCache(): void {
  glbBufferCache.clear();
}
