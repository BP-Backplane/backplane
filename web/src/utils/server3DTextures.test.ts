import { describe, expect, it, vi } from "vitest";
import * as THREE from "three";
import { TexturePool, updateGPUShroudTexture } from "./server3DTextures";

/** 最小纹理替身：只需 dispose 行为，无需真实 WebGL 资源。 */
function stubTexture(): THREE.CanvasTexture & { dispose: ReturnType<typeof vi.fn> } {
  return { dispose: vi.fn() } as unknown as THREE.CanvasTexture & {
    dispose: ReturnType<typeof vi.fn>;
  };
}

describe("TexturePool", () => {
  it("track 返回原纹理并计入池大小", () => {
    const pool = new TexturePool();
    const a = stubTexture();
    const b = stubTexture();
    expect(pool.track(a)).toBe(a);
    expect(pool.track(b)).toBe(b);
    expect(pool.size).toBe(2);
  });

  it("release 将纹理移出池并 dispose", () => {
    const pool = new TexturePool();
    const a = stubTexture();
    const b = stubTexture();
    pool.track(a);
    pool.track(b);

    pool.release(a);
    expect(a.dispose).toHaveBeenCalledTimes(1);
    expect(pool.size).toBe(1);

    // 已释放的纹理不再被 disposeAll 二次 dispose
    pool.disposeAll();
    expect(a.dispose).toHaveBeenCalledTimes(1);
    expect(b.dispose).toHaveBeenCalledTimes(1);
    expect(pool.size).toBe(0);
  });

  it("release 未 track 过的纹理也只 dispose 一次且不崩溃", () => {
    const pool = new TexturePool();
    const a = stubTexture();
    pool.track(a);
    pool.release(a);
    pool.release(a); // 重复释放：不再在池中，但仍 dispose（幂等安全）
    expect(a.dispose).toHaveBeenCalledTimes(2);
    expect(pool.size).toBe(0);
  });

  it("disposeAll 释放全部并清空", () => {
    const pool = new TexturePool();
    const texes = Array.from({ length: 5 }, stubTexture);
    texes.forEach((t) => pool.track(t));
    pool.disposeAll();
    expect(pool.size).toBe(0);
    for (const t of texes) expect(t.dispose).toHaveBeenCalledTimes(1);
  });

  it("回归：槽位贴图反复 track/release 循环后池大小保持有界（#63 泄漏修复）", () => {
    const pool = new TexturePool();
    // 模拟 8 槽位 GPU 导风罩：每轮实时刷新替换一张贴图并释放旧图
    const slots = Array.from({ length: 8 }, stubTexture);
    slots.forEach((t) => pool.track(t));
    expect(pool.size).toBe(8);

    for (let round = 0; round < 200; round++) {
      slots.forEach((oldTex, i) => {
        const next = stubTexture();
        pool.track(next);
        pool.release(oldTex);
        slots[i] = next;
      });
    }

    // 200 轮 × 8 槽位 = 1600 次替换后，池中仍只有当前存活的 8 张
    expect(pool.size).toBe(8);
    for (const t of slots) expect(t.dispose).toHaveBeenCalledTimes(0);
    pool.disposeAll();
    expect(pool.size).toBe(0);
  });
});

describe("updateGPUShroudTexture", () => {
  function stubShroudCtx() {
    return {
      fillStyle: "",
      strokeStyle: "",
      lineWidth: 0,
      font: "",
      textAlign: "",
      fillRect: vi.fn(),
      strokeRect: vi.fn(),
      fillText: vi.fn(),
    };
  }

  it("就地重绘同一 canvas：不新建纹理，仅标记 needsUpdate", () => {
    const ctx = stubShroudCtx();
    const canvas = { getContext: vi.fn(() => ctx) };
    const tex = {
      image: canvas,
      needsUpdate: false,
    } as unknown as THREE.CanvasTexture;

    updateGPUShroudTexture(tex, {
      slotLabel: "GPU1",
      modelName: "H100",
      accentHex: "#38bdf8",
      tempC: 62,
      utilPct: 45,
      populated: true,
    });

    expect(canvas.getContext).toHaveBeenCalledTimes(1);
    expect(tex.needsUpdate).toBe(true);
    // 重绘内容包含型号与实时温度指示
    const texts = ctx.fillText.mock.calls.map((c) => String(c[0]));
    expect(texts).toContain("H100");
    expect(texts.some((t) => t.includes("62°C") && t.includes("45%"))).toBe(true);
  });
});