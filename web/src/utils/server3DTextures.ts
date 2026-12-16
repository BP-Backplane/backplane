import * as THREE from "three";
import type { BlueprintAcceleratorsSpec, BlueprintFrontEarSpec, HardwareBlueprint3D } from "../types/blueprint";

export class TexturePool {
  private items: THREE.Texture[] = [];

  /** 当前仍被池持有的纹理数量（供内存泄漏回归测试断言有界性）。 */
  get size(): number {
    return this.items.length;
  }

  track<T extends THREE.Texture>(tex: T): T {
    this.items.push(tex);
    return tex;
  }

  /**
   * 显式释放单张纹理：从池中移除并 dispose。用于贴图被就地替换/子组重建的
   * 场景，避免已 dispose 的 CanvasTexture 连同其 backing canvas 一直滞留池中。
   */
  release<T extends THREE.Texture>(tex: T): void {
    const idx = this.items.indexOf(tex);
    if (idx >= 0) {
      this.items.splice(idx, 1);
    }
    tex.dispose();
  }

  disposeAll() {
    for (const t of this.items) {
      t.dispose();
    }
    this.items = [];
  }
}

function makeCanvas(w: number, h: number): [HTMLCanvasElement, CanvasRenderingContext2D] {
  const canvas = document.createElement("canvas");
  canvas.width = w;
  canvas.height = h;
  const ctx = canvas.getContext("2d")!;
  return [canvas, ctx];
}

function finalizeTexture(pool: TexturePool, canvas: HTMLCanvasElement, repeatX = 1, repeatY = 1): THREE.CanvasTexture {
  const tex = new THREE.CanvasTexture(canvas);
  tex.colorSpace = THREE.SRGBColorSpace;
  tex.anisotropy = 8;
  if (repeatX !== 1 || repeatY !== 1) {
    tex.wrapS = THREE.RepeatWrapping;
    tex.wrapT = THREE.RepeatWrapping;
    tex.repeat.set(repeatX, repeatY);
  }
  tex.needsUpdate = true;
  return pool.track(tex);
}

/**
 * 生成拉丝金属/镀锌机箱钢板纹理（含细微水平拉丝与铆钉面板缝线）。
 */
export function createBrushedMetalTexture(
  pool: TexturePool,
  baseColor = "#2a313c",
  streakAlpha = 0.08
): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(512, 512);
  ctx.fillStyle = baseColor;
  ctx.fillRect(0, 0, 512, 512);

  // Horizontal brushed grain
  for (let y = 0; y < 512; y += 2) {
    const lum = (Math.sin(y * 12.9898) * 43758.5453) % 1;
    const bright = lum > 0 ? 255 : 0;
    ctx.fillStyle = `rgba(${bright},${bright},${bright},${(Math.abs(lum) * streakAlpha).toFixed(3)})`;
    ctx.fillRect(0, y, 512, 1.5);
  }

  // Subtle sheet-metal seam border & corner rivets
  ctx.strokeStyle = "rgba(255,255,255,0.06)";
  ctx.lineWidth = 2;
  ctx.strokeRect(8, 8, 496, 496);
  ctx.fillStyle = "rgba(180,195,215,0.22)";
  for (const [rx, ry] of [
    [22, 22],
    [490, 22],
    [22, 490],
    [490, 490],
  ]) {
    ctx.beginPath();
    ctx.arc(rx, ry, 4, 0, Math.PI * 2);
    ctx.fill();
  }
  return finalizeTexture(pool, canvas, 1, 1);
}

/**
 * 生成六边形蜂窝散热网孔 Alpha + Diffuse 纹理，用于前格栅、后部出风口与 PSU 散热面。
 */
export function createHoneycombGrilleTexture(pool: TexturePool, frameColor = "#1f2632"): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(256, 256);
  ctx.fillStyle = frameColor;
  ctx.fillRect(0, 0, 256, 256);

  const r = 10;
  const dx = r * 1.85;
  const dy = r * 1.6;
  ctx.fillStyle = "#06080d";
  for (let row = -1; row < 20; row++) {
    for (let col = -1; col < 18; col++) {
      const cx = col * dx + (row % 2 === 0 ? 0 : dx / 2);
      const cy = row * dy;
      ctx.beginPath();
      for (let i = 0; i < 6; i++) {
        const a = (Math.PI / 3) * i + Math.PI / 6;
        const px = cx + Math.cos(a) * (r * 0.78);
        const py = cy + Math.sin(a) * (r * 0.78);
        if (i === 0) ctx.moveTo(px, py);
        else ctx.lineTo(px, py);
      }
      ctx.closePath();
      ctx.fill();
    }
  }
  return finalizeTexture(pool, canvas, 3, 2);
}

/**
 * 生成 2048x2048 高精度服务器主板 PCB 贴图：含阻焊漆、铜箔差分走线、镀金定位孔、
 * SMD 贴片电容阵列以及依据官方图纸坐标绘制的精准白色丝印（CPU、DIMM 通道、PCH、PERC、M.2、OCP 等）。
 */
export function createMotherboardPCBTexture(
  pool: TexturePool,
  bp: HardwareBlueprint3D,
  showSilkscreen: boolean
): THREE.CanvasTexture {
  const W = 1536;
  const H = 1536;
  const [canvas, ctx] = makeCanvas(W, H);
  const mb = bp.motherboard;

  // Map chassis-local (x_mm, z_mm) -> PCB canvas pixel (u, v)
  // On Three.js BoxGeometry top face (+Y): u=0 -> -X, u=1 -> +X; v=0 -> -Z (rear), v=1 -> +Z (front)
  const toU = (xMm: number) => ((xMm - (mb.x_mm - mb.width_mm / 2)) / mb.width_mm) * W;
  const toV = (zMm: number) => ((zMm - (mb.z_mm - mb.depth_mm / 2)) / mb.depth_mm) * H;
  const scaleX = W / mb.width_mm;
  const scaleZ = H / mb.depth_mm;

  // 1. Solder mask base
  ctx.fillStyle = mb.color || "#0b362a";
  ctx.fillRect(0, 0, W, H);

  // Subtle fiberglass weave & copper plane tint
  ctx.strokeStyle = "rgba(38, 128, 92, 0.14)";
  ctx.lineWidth = 2;
  for (let x = 24; x < W; x += 36) {
    ctx.beginPath();
    ctx.moveTo(x, 0);
    ctx.lineTo(x, H);
    ctx.stroke();
  }
  for (let y = 24; y < H; y += 36) {
    ctx.beginPath();
    ctx.moveTo(0, y);
    ctx.lineTo(W, y);
    ctx.stroke();
  }

  // Board perimeter gold ground trace + mounting screw standoffs
  ctx.strokeStyle = "rgba(212, 175, 55, 0.45)";
  ctx.lineWidth = 6;
  ctx.strokeRect(18, 18, W - 36, H - 36);

  const standoffs = [
    [48, 48],
    [W / 2, 48],
    [W - 48, 48],
    [48, H / 2],
    [W - 48, H / 2],
    [48, H - 48],
    [W / 2, H - 48],
    [W - 48, H - 48],
  ];
  for (const [sx, sy] of standoffs) {
    ctx.fillStyle = "#d4af37";
    ctx.beginPath();
    ctx.arc(sx, sy, 18, 0, Math.PI * 2);
    ctx.fill();
    ctx.fillStyle = "#111827";
    ctx.beginPath();
    ctx.arc(sx, sy, 8, 0, Math.PI * 2);
    ctx.fill();
  }

  // 2. Copper differential signal buses between CPUs & DIMM banks / rear risers
  ctx.strokeStyle = "rgba(74, 222, 128, 0.2)";
  ctx.lineWidth = 3;
  for (const cpu of mb.cpus) {
    const cu = toU(cpu.x_mm);
    const cv = toV(cpu.z_mm);
    // Bus lanes toward rear PCIe risers (v -> 0)
    for (let k = -4; k <= 4; k++) {
      ctx.beginPath();
      ctx.moveTo(cu + k * 14, cv);
      ctx.lineTo(cu + k * 14, Math.max(40, cv - 220));
      ctx.lineTo(cu + k * 18, 60);
      ctx.stroke();
    }
    // Bus lanes to flanking DIMMs
    for (let k = -3; k <= 3; k++) {
      ctx.beginPath();
      ctx.moveTo(cu - 180, cv + k * 34);
      ctx.lineTo(cu + 180, cv + k * 34);
      ctx.stroke();
    }
  }

  // Inter-CPU UPI / HCCS copper bus lines
  if (mb.cpus.length >= 2) {
    ctx.strokeStyle = "rgba(251, 191, 36, 0.24)";
    ctx.lineWidth = 4;
    for (let i = 0; i < mb.cpus.length; i += 2) {
      if (i + 1 < mb.cpus.length) {
        const a = mb.cpus[i];
        const b = mb.cpus[i + 1];
        for (let line = -3; line <= 3; line++) {
          ctx.beginPath();
          ctx.moveTo(toU(a.x_mm), toV(a.z_mm) + line * 14);
          ctx.lineTo(toU(b.x_mm), toV(b.z_mm) + line * 14);
          ctx.stroke();
        }
      }
    }
  }

  // 3. Silkscreen outlines & labels
  if (showSilkscreen) {
    ctx.fillStyle = "rgba(241, 245, 249, 0.9)";
    ctx.strokeStyle = "rgba(241, 245, 249, 0.75)";
    ctx.lineWidth = 3;

    // Board Part Number header silkscreen along rear/front edge
    ctx.font = "bold 26px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.textAlign = "center";
    ctx.fillText(
      mb.board_silkscreen || `${bp.brand.toUpperCase()} ${bp.model} SYSTEM BOARD`,
      W / 2,
      H - 36
    );

    // CPU Socket outlines + silkscreen labels + VRM choke pads
    for (const cpu of mb.cpus) {
      const cu = toU(cpu.x_mm);
      const cv = toV(cpu.z_mm);
      const sw = cpu.size_mm * scaleX;
      const sh = cpu.size_mm * scaleZ;
      ctx.strokeRect(cu - sw / 2 - 8, cv - sh / 2 - 8, sw + 16, sh + 16);

      // Pin-1 orientation triangle
      ctx.fillStyle = "#facc15";
      ctx.beginPath();
      ctx.moveTo(cu - sw / 2 - 6, cv - sh / 2 - 6);
      ctx.lineTo(cu - sw / 2 + 16, cv - sh / 2 - 6);
      ctx.lineTo(cu - sw / 2 - 6, cv - sh / 2 + 16);
      ctx.closePath();
      ctx.fill();

      // VRM solid capacitors row above CPU
      ctx.fillStyle = "#cbd5e1";
      for (let v = -3; v <= 3; v++) {
        ctx.beginPath();
        ctx.arc(cu + v * 28, cv - sh / 2 - 26, 7, 0, Math.PI * 2);
        ctx.fill();
      }

      ctx.fillStyle = "#f8fafc";
      ctx.font = "bold 28px ui-monospace, SFMono-Regular, Menlo, monospace";
      ctx.textAlign = "center";
      ctx.fillText(cpu.id, cu, cv + sh / 2 + 34);
    }

    // DIMM channel silkscreen labels right at the exact end of each DIMM slot!
    for (const bank of mb.dimm_banks) {
      for (let s = 0; s < bank.slots; s++) {
        const offsetMm = (s - (bank.slots - 1) / 2) * bank.pitch_mm;
        const dx = bank.orientation === "z" ? bank.x_mm + offsetMm : bank.x_mm;
        const dz = bank.orientation === "x" ? bank.z_mm + offsetMm : bank.z_mm;
        const du = toU(dx);
        const dv = toV(dz);
        const lenPx = bank.length_mm * scaleZ;

        // Solder pad footprint
        ctx.fillStyle = "rgba(15, 23, 42, 0.75)";
        ctx.fillRect(du - 7, dv - lenPx / 2, 14, lenPx);

        const slotLbl = bank.slot_labels?.[s];
        if (slotLbl) {
          ctx.save();
          ctx.translate(du, dv + lenPx / 2 + 22);
          ctx.rotate(-Math.PI / 2);
          ctx.fillStyle = "rgba(226, 232, 240, 0.92)";
          ctx.font = "bold 16px ui-monospace, SFMono-Regular, Menlo, monospace";
          ctx.textAlign = "right";
          ctx.fillText(slotLbl.replace(/^CPU\d+_DIMM_/, ""), 0, 5);
          ctx.restore();
        }
      }
    }

    // Board features silkscreen (PCH, PERC, M.2, CMOS, OCP, NDC)
    for (const feat of mb.board_features ?? []) {
      const fu = toU(feat.x_mm);
      const fv = toV(feat.z_mm);
      const fw = feat.width_mm * scaleX;
      const fh = feat.depth_mm * scaleZ;
      ctx.strokeStyle = "rgba(241, 245, 249, 0.7)";
      ctx.lineWidth = 2.5;
      ctx.strokeRect(fu - fw / 2 - 4, fv - fh / 2 - 4, fw + 8, fh + 8);
      if (feat.silkscreen) {
        ctx.fillStyle = "#e2e8f0";
        ctx.font = "bold 20px ui-monospace, SFMono-Regular, Menlo, monospace";
        ctx.textAlign = "center";
        ctx.fillText(feat.silkscreen, fu, fv + fh / 2 + 24);
      }
    }

    // PCIe Switches silkscreen
    for (const sw of mb.pcie_switches ?? []) {
      const su = toU(sw.x_mm);
      const sv = toV(sw.z_mm);
      const sww = sw.width_mm * scaleX;
      const swh = sw.depth_mm * scaleZ;
      ctx.strokeStyle = "rgba(251, 191, 36, 0.85)";
      ctx.lineWidth = 3;
      ctx.strokeRect(su - sww / 2 - 6, sv - swh / 2 - 6, sww + 12, swh + 12);
      ctx.fillStyle = "#fde68a";
      ctx.font = "bold 20px ui-monospace, SFMono-Regular, Menlo, monospace";
      ctx.textAlign = "center";
      ctx.fillText(sw.id, su, sv + swh / 2 + 24);
    }

    // Rear riser connector silkscreen markers
    for (const riser of bp.pcie_risers ?? []) {
      const ru = toU(riser.x_mm);
      const rv = Math.max(85, toV(riser.z_mm));
      ctx.fillStyle = "#f8fafc";
      ctx.font = "bold 20px ui-monospace, SFMono-Regular, Menlo, monospace";
      ctx.textAlign = "center";
      ctx.fillText(riser.silkscreen || riser.id.toUpperCase(), ru, rv);
    }
  }

  return finalizeTexture(pool, canvas, 1, 1);
}

/**
 * 生成加速卡基座 PCB 贴图（SXM2 NVLink / Ascend OAM HCCS / GPU 抽屉底板）。
 */
export function createAcceleratorBaseboardTexture(
  pool: TexturePool,
  acc: BlueprintAcceleratorsSpec,
  showSilkscreen: boolean
): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(1024, 768);
  ctx.fillStyle = "#0a221d";
  ctx.fillRect(0, 0, 1024, 768);

  // High-speed mesh copper traces
  ctx.strokeStyle =
    acc.interconnect === "hccs"
      ? "rgba(245, 158, 11, 0.28)"
      : acc.interconnect === "nvlink"
        ? "rgba(16, 185, 129, 0.28)"
        : "rgba(56, 189, 248, 0.25)";
  ctx.lineWidth = 3;
  for (let y = 120; y < 650; y += 26) {
    ctx.beginPath();
    ctx.moveTo(40, y);
    ctx.lineTo(984, y);
    ctx.stroke();
  }
  ctx.strokeStyle = "rgba(212, 175, 55, 0.5)";
  ctx.lineWidth = 5;
  ctx.strokeRect(14, 14, 996, 740);

  if (showSilkscreen && acc.baseboard_silkscreen) {
    ctx.fillStyle = "#e2e8f0";
    ctx.font = "bold 24px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.textAlign = "center";
    ctx.fillText(acc.baseboard_silkscreen, 512, 725);
  }
  return finalizeTexture(pool, canvas, 1, 1);
}

/**
 * 生成前部热插拔硬盘托架面板贴图（含通风微孔、品牌释放卡扣、盘位编号丝印、状态指示灯与协议标签）。
 */
export function createDriveCaddyFaceTexture(
  pool: TexturePool,
  opts: {
    bayLabel: string;
    populated: boolean;
    transport?: string;
    latchStyle?: string;
    modelShort?: string;
  }
): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(256, 96);
  ctx.fillStyle = opts.populated ? "#1d2430" : "#11151d";
  ctx.fillRect(0, 0, 256, 96);

  // Outer metallic bezel frame
  ctx.strokeStyle = opts.populated ? "#475569" : "#242c3a";
  ctx.lineWidth = 4;
  ctx.strokeRect(3, 3, 250, 90);

  // Release button on left side
  const latchHex = !opts.populated
    ? "#262e3d"
    : opts.latchStyle === "dell-burgundy"
      ? "#9f1239"
      : opts.latchStyle === "inspur-cyan"
        ? "#0284c7"
        : opts.latchStyle === "huakun-amber"
          ? "#d97706"
          : opts.latchStyle === "hpe-teal"
            ? "#01a982"
            : opts.latchStyle === "enginetech-emerald"
              ? "#10b981"
              : "#38bdf8";

  ctx.fillStyle = latchHex;
  ctx.fillRect(10, 14, 28, 68);
  ctx.fillStyle = "rgba(255,255,255,0.28)";
  ctx.fillRect(14, 22, 6, 52);

  // Perforated cooling slots in middle
  ctx.fillStyle = "#080b10";
  for (let x = 50; x < 180; x += 14) {
    for (let y = 16; y < 74; y += 14) {
      ctx.fillRect(x, y, 8, 8);
    }
  }

  // Right handle bar + Bay number silkscreen + status LEDs
  ctx.fillStyle = "#2b3444";
  ctx.fillRect(186, 10, 60, 76);

  // Activity + Health LEDs
  ctx.fillStyle = opts.populated ? "#22c55e" : "#1e293b";
  ctx.beginPath();
  ctx.arc(200, 28, 5, 0, Math.PI * 2);
  ctx.fill();
  ctx.fillStyle = opts.populated ? "#38bdf8" : "#1e293b";
  ctx.beginPath();
  ctx.arc(218, 28, 4, 0, Math.PI * 2);
  ctx.fill();

  // Bay number silkscreen
  ctx.fillStyle = "#f8fafc";
  ctx.font = "bold 20px ui-monospace, SFMono-Regular, Menlo, monospace";
  ctx.textAlign = "center";
  ctx.fillText(opts.bayLabel, 216, 58);

  // Transport tag (NVMe / SAS / SATA)
  const tag = opts.populated ? (opts.transport || "HDD").toUpperCase().slice(0, 4) : "EMPTY";
  ctx.fillStyle =
    tag === "NVME" ? "#fbbf24" : tag === "SAS" ? "#38bdf8" : opts.populated ? "#34d399" : "#64748b";
  ctx.font = "bold 14px ui-monospace, SFMono-Regular, Menlo, monospace";
  ctx.fillText(tag, 216, 78);

  return finalizeTexture(pool, canvas, 1, 1);
}

/**
 * 生成机箱前左右挂耳控制面板贴图（Dell 蓝光 LCD 屏 / 品牌丝印 / 电源键 / UID / USB / VGA）。
 */
export function createFrontEarTexture(
  pool: TexturePool,
  opts: {
    side: "left" | "right";
    spec?: BlueprintFrontEarSpec;
    accentColor: string;
    hostname: string;
    fallbackLabel: string;
  }
): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(160, 320);
  ctx.fillStyle = "#202733";
  ctx.fillRect(0, 0, 160, 320);

  // Metallic bevel
  ctx.strokeStyle = "#475569";
  ctx.lineWidth = 5;
  ctx.strokeRect(4, 4, 152, 312);

  // Brand accent stripe
  ctx.fillStyle = opts.accentColor;
  ctx.fillRect(14, 16, 132, 10);

  const label = opts.spec?.label || opts.fallbackLabel;
  ctx.fillStyle = "#f8fafc";
  ctx.font = "bold 16px ui-monospace, SFMono-Regular, Menlo, monospace";
  ctx.textAlign = "center";
  ctx.fillText(label.slice(0, 14), 80, 52);

  if (opts.spec?.has_lcd) {
    // Glowing Dell/Inspur LCD diagnostic screen
    ctx.fillStyle = "#0c4a6e";
    ctx.fillRect(16, 76, 128, 72);
    ctx.strokeStyle = "#38bdf8";
    ctx.lineWidth = 3;
    ctx.strokeRect(16, 76, 128, 72);
    ctx.fillStyle = "#e0f2fe";
    ctx.font = "bold 14px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText("SYSTEM OK", 80, 104);
    ctx.font = "13px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText(opts.hostname.slice(0, 12), 80, 132);

    // LCD navigation buttons (< ✓ >)
    ctx.fillStyle = "#334155";
    ctx.fillRect(24, 158, 30, 18);
    ctx.fillRect(65, 158, 30, 18);
    ctx.fillRect(106, 158, 30, 18);
  }

  if (opts.spec?.has_power_btn) {
    ctx.strokeStyle = "#22c55e";
    ctx.lineWidth = 4;
    ctx.beginPath();
    ctx.arc(80, 112, 20, 0, Math.PI * 2);
    ctx.stroke();
    ctx.fillStyle = "#14532d";
    ctx.fill();
    ctx.fillStyle = "#86efac";
    ctx.font = "bold 12px sans-serif";
    ctx.fillText("PWR", 80, 117);
  }

  // USB 3.0 blue tongue ports
  const usbCount = opts.spec?.usb_count ?? (opts.spec?.has_idrac_usb ? 1 : 0);
  for (let i = 0; i < usbCount; i++) {
    const uy = 196 + i * 34;
    ctx.fillStyle = "#0f172a";
    ctx.fillRect(46, uy, 68, 22);
    ctx.strokeStyle = "#64748b";
    ctx.lineWidth = 2;
    ctx.strokeRect(46, uy, 68, 22);
    ctx.fillStyle = "#0284c7";
    ctx.fillRect(52, uy + 5, 56, 7);
  }

  if (opts.spec?.has_vga) {
    ctx.fillStyle = "#1d4ed8";
    ctx.fillRect(42, 268, 76, 30);
    ctx.strokeStyle = "#cbd5e1";
    ctx.lineWidth = 2;
    ctx.strokeRect(42, 268, 76, 30);
    ctx.fillStyle = "#dbeafe";
    ctx.font = "bold 12px monospace";
    ctx.fillText("VGA", 80, 287);
  }

  return finalizeTexture(pool, canvas, 1, 1);
}

/**
 * 生成加速卡/GPU/NPU 顶部导风罩贴图（含散热鳍片纹路、型号与槽位丝印、实时温度/算力指示条）。
 */
export function createGPUShroudTexture(
  pool: TexturePool,
  opts: {
    slotLabel: string;
    modelName: string;
    accentHex: string;
    tempC?: number;
    utilPct?: number;
    populated: boolean;
  }
): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(512, 256);
  drawGPUShroud(ctx, opts);
  return finalizeTexture(pool, canvas, 1, 1);
}

/**
 * 就地重绘已存在的导风罩贴图：复用同一张 canvas 与 GPU 纹理对象，
 * 仅标记 needsUpdate，避免每次实时指标刷新都新建 CanvasTexture 造成池内滞留。
 */
export function updateGPUShroudTexture(
  tex: THREE.CanvasTexture,
  opts: {
    slotLabel: string;
    modelName: string;
    accentHex: string;
    tempC?: number;
    utilPct?: number;
    populated: boolean;
  }
): void {
  const canvas = tex.image as HTMLCanvasElement;
  const ctx = canvas.getContext("2d");
  if (!ctx) return;
  drawGPUShroud(ctx, opts);
  tex.needsUpdate = true;
}

type GPUShroudOpts = {
  slotLabel: string;
  modelName: string;
  accentHex: string;
  tempC?: number;
  utilPct?: number;
  populated: boolean;
};

function drawGPUShroud(ctx: CanvasRenderingContext2D, opts: GPUShroudOpts): void {
  ctx.fillStyle = opts.populated ? "#161d28" : "#10141c";
  ctx.fillRect(0, 0, 512, 256);

  // Machined metallic fin stripes
  ctx.fillStyle = opts.populated ? "rgba(148,163,184,0.12)" : "rgba(100,116,139,0.06)";
  for (let x = 18; x < 494; x += 14) {
    ctx.fillRect(x, 14, 6, 228);
  }

  // Shroud frame & brand accent stripe
  ctx.strokeStyle = opts.populated ? "#475569" : "#232a36";
  ctx.lineWidth = 6;
  ctx.strokeRect(6, 6, 500, 244);

  ctx.fillStyle = opts.accentHex;
  ctx.fillRect(14, 14, 484, 12);

  // Silkscreen Model + Slot badge
  ctx.fillStyle = "#f8fafc";
  ctx.font = "bold 30px ui-monospace, SFMono-Regular, Menlo, monospace";
  ctx.textAlign = "left";
  ctx.fillText(opts.modelName.slice(0, 20), 28, 92);

  ctx.fillStyle = "#94a3b8";
  ctx.font = "bold 22px ui-monospace, SFMono-Regular, Menlo, monospace";
  ctx.fillText(opts.slotLabel, 28, 130);

  if (opts.populated && opts.tempC !== undefined) {
    ctx.fillStyle = opts.accentHex;
    ctx.font = "bold 28px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText(`${opts.tempC}°C  ·  ${opts.utilPct ?? 0}%`, 28, 188);

    // Live utilization bar
    ctx.fillStyle = "#0f172a";
    ctx.fillRect(28, 206, 456, 18);
    ctx.fillStyle = opts.accentHex;
    ctx.fillRect(28, 206, Math.max(8, Math.round(4.56 * (opts.utilPct ?? 0))), 18);
  }
}

/**
 * 生成紧凑清晰的丝印铭牌贴图（用于风扇模块 FAN1..8、PSU1..4、PCIe Riser 标号、后部 I/O 标注）。
 */
export function createSilkscreenTagTexture(
  pool: TexturePool,
  text: string,
  opts?: { bg?: string; fg?: string; accent?: string }
): THREE.CanvasTexture {
  const [canvas, ctx] = makeCanvas(256, 72);
  ctx.fillStyle = opts?.bg ?? "#111827";
  ctx.fillRect(0, 0, 256, 72);
  ctx.strokeStyle = opts?.accent ?? "#475569";
  ctx.lineWidth = 4;
  ctx.strokeRect(3, 3, 250, 66);

  if (opts?.accent) {
    ctx.fillStyle = opts.accent;
    ctx.fillRect(6, 6, 10, 60);
  }
  ctx.fillStyle = opts?.fg ?? "#f8fafc";
  ctx.font = "bold 26px ui-monospace, SFMono-Regular, Menlo, monospace";
  ctx.textAlign = "center";
  ctx.textBaseline = "middle";
  ctx.fillText(text.slice(0, 18), 132, 38);

  return finalizeTexture(pool, canvas, 1, 1);
}
