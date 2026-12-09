import * as THREE from "three";
import type {
  BlueprintBoardFeatureSpec,
  BlueprintCPUPlacement,
  BlueprintPCIeRiserSpec,
  BlueprintPSUSpec,
  BlueprintRearIOSpec,
} from "../types/blueprint";
import type { GraphNode } from "../types/backplane";
import { createSilkscreenTagTexture, type TexturePool } from "./server3DTextures";

export const MM_TO_UNIT = 0.01;

/**
 * 构建带铜底座、4 根铜热管、16 片冲压铝散热鳍片与四角弹簧螺钉的高精细 CPU 散热器组件。
 */
export function buildCPUHeatsink(cpu: BlueprintCPUPlacement): {
  group: THREE.Group;
  hitTarget: THREE.Mesh;
} {
  const group = new THREE.Group();
  const s = cpu.size_mm * MM_TO_UNIT;
  const h = cpu.heatsink_h_mm * MM_TO_UNIT;
  const cx = cpu.x_mm * MM_TO_UNIT;
  const cy = cpu.y_mm * MM_TO_UNIT;
  const cz = cpu.z_mm * MM_TO_UNIT;
  group.position.set(cx, cy, cz);

  // Socket ILM retention frame
  const ilm = new THREE.Mesh(
    new THREE.BoxGeometry(s * 1.06, 0.045, s * 1.06),
    new THREE.MeshStandardMaterial({ color: 0x1e2530, metalness: 0.7, roughness: 0.4 })
  );
  ilm.position.y = 0.022;
  group.add(ilm);

  // Nickel-copper thermal baseplate
  const baseplate = new THREE.Mesh(
    new THREE.BoxGeometry(s * 0.92, 0.06, s * 0.92),
    new THREE.MeshStandardMaterial({ color: 0xb46a3c, metalness: 0.88, roughness: 0.25 })
  );
  baseplate.position.y = 0.07;
  group.add(baseplate);

  // Stamped thin aluminum fin stack (16 airflow channels aligned front-to-back along Z)
  const finCount = 16;
  const finMat = new THREE.MeshStandardMaterial({
    color: 0xcbd5e1,
    metalness: 0.9,
    roughness: 0.22,
  });
  const finGeo = new THREE.BoxGeometry(0.014, h * 0.82, s * 0.94);
  for (let i = 0; i < finCount; i++) {
    const fx = -s * 0.44 + (s * 0.88 * i) / (finCount - 1);
    const fin = new THREE.Mesh(finGeo, finMat);
    fin.position.set(fx, 0.09 + (h * 0.82) / 2, 0);
    group.add(fin);
  }

  // Copper heatpipe tips emerging along top edge
  const pipeCount = cpu.heatpipes ?? 4;
  const pipeMat = new THREE.MeshStandardMaterial({ color: 0xd97742, metalness: 0.92, roughness: 0.2 });
  const pipeGeo = new THREE.CylinderGeometry(0.024, 0.024, h * 0.86, 10);
  for (let p = 0; p < pipeCount; p++) {
    const px = -s * 0.3 + (s * 0.6 * p) / Math.max(1, pipeCount - 1);
    for (const side of [-1, 1]) {
      const pipe = new THREE.Mesh(pipeGeo, pipeMat);
      pipe.position.set(px, 0.09 + (h * 0.86) / 2, side * (s * 0.36));
      group.add(pipe);
    }
  }

  // Top brushed retention cap & 4 corner Torx spring screws
  const screwMat = new THREE.MeshStandardMaterial({ color: 0xe2e8f0, metalness: 0.95, roughness: 0.15 });
  const screwGeo = new THREE.CylinderGeometry(0.028, 0.028, 0.09, 8);
  for (const sx of [-1, 1]) {
    for (const sz of [-1, 1]) {
      const screw = new THREE.Mesh(screwGeo, screwMat);
      screw.position.set(sx * (s * 0.48), 0.08, sz * (s * 0.48));
      group.add(screw);
    }
  }

  // Invisible bounding hit target for crisp raycasting
  const hitTarget = new THREE.Mesh(
    new THREE.BoxGeometry(s * 1.04, h + 0.08, s * 1.04),
    new THREE.MeshBasicMaterial({ visible: false })
  );
  hitTarget.position.y = (h + 0.08) / 2;
  group.add(hitTarget);

  return { group, hitTarget };
}

/**
 * 构建带双侧配色锁扣（White / Black / Green / Cyan / Amber）与金属散热马甲的 DDR4 DIMM 内存插槽/模组。
 */
export function buildDIMMModule(opts: {
  x: number;
  baseY: number;
  z: number;
  length: number;
  orientation: "z" | "x";
  populated: boolean;
  latchColor?: string;
}): { group: THREE.Group; hitTarget: THREE.Mesh } {
  const group = new THREE.Group();
  group.position.set(opts.x, opts.baseY, opts.z);
  if (opts.orientation === "x") {
    group.rotation.y = Math.PI / 2;
  }

  // Physical plastic slot socket
  const socket = new THREE.Mesh(
    new THREE.BoxGeometry(0.044, 0.075, opts.length),
    new THREE.MeshStandardMaterial({ color: 0x161b24, metalness: 0.25, roughness: 0.72 })
  );
  socket.position.y = 0.038;
  group.add(socket);

  // Color-coded ejector latches at both ends (matching official Dell/Inspur/HPE/HuaKun manuals)
  const latchHex = opts.latchColor || "#e2e8f0";
  const latchMat = new THREE.MeshStandardMaterial({
    color: new THREE.Color(latchHex),
    metalness: 0.2,
    roughness: 0.5,
  });
  for (const end of [-1, 1]) {
    const latch = new THREE.Mesh(new THREE.BoxGeometry(0.056, 0.11, 0.055), latchMat);
    latch.position.set(0, 0.06, end * (opts.length / 2 + 0.02));
    group.add(latch);
  }

  if (opts.populated) {
    // Gold edge finger strip
    const gold = new THREE.Mesh(
      new THREE.BoxGeometry(0.018, 0.03, opts.length * 0.92),
      new THREE.MeshStandardMaterial({ color: 0xd4af37, metalness: 0.92, roughness: 0.22 })
    );
    gold.position.y = 0.08;
    group.add(gold);

    // Metallic RDIMM/LRDIMM heatspreader body
    const stick = new THREE.Mesh(
      new THREE.BoxGeometry(0.032, 0.27, opts.length * 0.96),
      new THREE.MeshStandardMaterial({
        color: 0x0f2b46,
        emissive: new THREE.Color(0x0369a1),
        emissiveIntensity: 0.22,
        metalness: 0.78,
        roughness: 0.28,
      })
    );
    stick.position.y = 0.21;
    group.add(stick);

    // Brushed top spine trim
    const spine = new THREE.Mesh(
      new THREE.BoxGeometry(0.036, 0.025, opts.length * 0.96),
      new THREE.MeshStandardMaterial({ color: 0x38bdf8, metalness: 0.85, roughness: 0.22 })
    );
    spine.position.y = 0.35;
    group.add(spine);
  }

  const totalH = opts.populated ? 0.37 : 0.12;
  const hitTarget = new THREE.Mesh(
    new THREE.BoxGeometry(0.06, totalH, opts.length + 0.08),
    new THREE.MeshBasicMaterial({ visible: false })
  );
  hitTarget.position.y = totalH / 2;
  group.add(hitTarget);
  return { group, hitTarget };
}

/**
 * 构建主板特征部件：CMOS CR2032 纽扣电池、M.2 2280 NVMe SSD、PCH 芯片组散热片、PERC RAID/OCP/NDC 子卡。
 */
export function buildBoardFeature(
  feat: BlueprintBoardFeatureSpec,
  mbTopY: number
): { group: THREE.Group; hitTarget: THREE.Mesh } {
  const group = new THREE.Group();
  const fw = feat.width_mm * MM_TO_UNIT;
  const fd = feat.depth_mm * MM_TO_UNIT;
  const fh = (feat.height_mm ?? 14) * MM_TO_UNIT;
  group.position.set(feat.x_mm * MM_TO_UNIT, mbTopY, feat.z_mm * MM_TO_UNIT);

  if (feat.kind === "cmos") {
    const holder = new THREE.Mesh(
      new THREE.CylinderGeometry(fw * 0.54, fw * 0.54, 0.04, 20),
      new THREE.MeshStandardMaterial({ color: 0x18181b, roughness: 0.7 })
    );
    holder.position.y = 0.02;
    group.add(holder);

    const coin = new THREE.Mesh(
      new THREE.CylinderGeometry(fw * 0.45, fw * 0.45, 0.032, 20),
      new THREE.MeshStandardMaterial({ color: 0xe2e8f0, metalness: 0.96, roughness: 0.12 })
    );
    coin.position.y = 0.042;
    group.add(coin);
  } else if (feat.kind === "m2") {
    // M.2 2280 SSD gumstick + NAND packages + standoff screw
    const pcb = new THREE.Mesh(
      new THREE.BoxGeometry(fw, 0.02, fd),
      new THREE.MeshStandardMaterial({ color: 0x0f253f, metalness: 0.35, roughness: 0.55 })
    );
    pcb.position.y = 0.045;
    group.add(pcb);

    const chipMat = new THREE.MeshStandardMaterial({ color: 0x18181b, roughness: 0.5 });
    for (const zOff of [-0.22, 0.04, 0.24]) {
      const nand = new THREE.Mesh(new THREE.BoxGeometry(fw * 0.78, 0.018, fd * 0.2), chipMat);
      nand.position.set(0, 0.062, zOff * fd);
      group.add(nand);
    }
    const screw = new THREE.Mesh(
      new THREE.CylinderGeometry(0.025, 0.025, 0.06, 10),
      new THREE.MeshStandardMaterial({ color: 0xd4af37, metalness: 0.92, roughness: 0.2 })
    );
    screw.position.set(0, 0.035, fd * 0.48);
    group.add(screw);
  } else if (feat.kind === "pch") {
    const base = new THREE.Mesh(
      new THREE.BoxGeometry(fw, fh * 0.35, fd),
      new THREE.MeshStandardMaterial({ color: 0x181d25, metalness: 0.8, roughness: 0.35 })
    );
    base.position.y = fh * 0.175;
    group.add(base);

    const finMat = new THREE.MeshStandardMaterial({ color: 0x334155, metalness: 0.85, roughness: 0.28 });
    for (let i = -2; i <= 2; i++) {
      const fin = new THREE.Mesh(new THREE.BoxGeometry(fw * 0.94, fh * 0.65, fd * 0.09), finMat);
      fin.position.set(0, fh * 0.66, i * (fd * 0.18));
      group.add(fin);
    }
  } else {
    // PERC Mini / OCP 3.0 / NDC / IDSDM mezzanine card
    const cardPcb = new THREE.Mesh(
      new THREE.BoxGeometry(fw, 0.025, fd),
      new THREE.MeshStandardMaterial({ color: 0x0b3a2e, metalness: 0.35, roughness: 0.6 })
    );
    cardPcb.position.y = 0.07;
    group.add(cardPcb);

    const icHs = new THREE.Mesh(
      new THREE.BoxGeometry(fw * 0.46, fh * 0.65, fd * 0.46),
      new THREE.MeshStandardMaterial({ color: 0x475569, metalness: 0.85, roughness: 0.25 })
    );
    icHs.position.y = 0.08 + fh * 0.32;
    group.add(icHs);
  }

  const hitTarget = new THREE.Mesh(
    new THREE.BoxGeometry(Math.max(fw, 0.2), Math.max(fh, 0.12), Math.max(fd, 0.2)),
    new THREE.MeshBasicMaterial({ visible: false })
  );
  hitTarget.position.y = Math.max(fh, 0.12) / 2;
  group.add(hitTarget);
  return { group, hitTarget };
}

/**
 * 构建带风道环、7 叶后掠扇叶、品牌热插拔提手与顶部丝印铭牌的系统风扇模块。
 */
export function buildHotSwapFanModule(
  pool: TexturePool,
  opts: {
    x: number;
    y: number;
    z: number;
    radius: number;
    depth: number;
    label: string;
    tabColor: string;
    showSilkscreen: boolean;
  }
): { group: THREE.Group; rotor: THREE.Group; hitTarget: THREE.Mesh } {
  const group = new THREE.Group();
  group.position.set(opts.x, opts.y, opts.z);

  const boxW = opts.radius * 2.04;
  const frameMat = new THREE.MeshStandardMaterial({ color: 0x161c26, metalness: 0.55, roughness: 0.5 });

  // Outer 4-wall housing so air tunnel is hollow & blades are clearly visible
  const wallT = 0.055;
  const topW = new THREE.Mesh(new THREE.BoxGeometry(boxW, wallT, opts.depth), frameMat);
  topW.position.y = boxW / 2 - wallT / 2;
  group.add(topW);
  const botW = new THREE.Mesh(new THREE.BoxGeometry(boxW, wallT, opts.depth), frameMat);
  botW.position.y = -boxW / 2 + wallT / 2;
  group.add(botW);
  for (const side of [-1, 1]) {
    const sw = new THREE.Mesh(new THREE.BoxGeometry(wallT, boxW, opts.depth), frameMat);
    sw.position.x = side * (boxW / 2 - wallT / 2);
    group.add(sw);
  }

  // Circular shroud ring
  const duct = new THREE.Mesh(
    new THREE.TorusGeometry(opts.radius * 0.9, 0.032, 8, 24),
    new THREE.MeshStandardMaterial({ color: 0x263142, metalness: 0.6, roughness: 0.4 })
  );
  group.add(duct);

  // Colored hot-swap release handle on top
  const tab = new THREE.Mesh(
    new THREE.BoxGeometry(boxW * 0.42, 0.055, opts.depth * 0.46),
    new THREE.MeshStandardMaterial({
      color: new THREE.Color(opts.tabColor),
      metalness: 0.25,
      roughness: 0.45,
    })
  );
  tab.position.y = boxW / 2 + 0.025;
  group.add(tab);

  // Silkscreen FAN1..FAN8 plate on top of housing
  if (opts.showSilkscreen) {
    const tagTex = createSilkscreenTagTexture(pool, opts.label, {
      bg: "#0f172a",
      fg: "#f8fafc",
      accent: opts.tabColor,
    });
    const plate = new THREE.Mesh(
      new THREE.PlaneGeometry(boxW * 0.62, opts.depth * 0.52),
      new THREE.MeshBasicMaterial({ map: tagTex })
    );
    plate.rotation.x = -Math.PI / 2;
    plate.position.set(0, boxW / 2 + 0.058, 0);
    group.add(plate);
  }

  // Rotating 7-blade impeller
  const rotor = new THREE.Group();
  const hub = new THREE.Mesh(
    new THREE.CylinderGeometry(opts.radius * 0.28, opts.radius * 0.28, opts.depth * 0.68, 16),
    new THREE.MeshStandardMaterial({ color: 0x3b4759, metalness: 0.72, roughness: 0.3 })
  );
  hub.rotation.x = Math.PI / 2;
  rotor.add(hub);

  const bladeMat = new THREE.MeshStandardMaterial({ color: 0x64748b, metalness: 0.45, roughness: 0.38 });
  for (let b = 0; b < 7; b++) {
    const pivot = new THREE.Group();
    pivot.rotation.z = (b * Math.PI * 2) / 7;
    const blade = new THREE.Mesh(new THREE.BoxGeometry(opts.radius * 0.72, 0.08, 0.028), bladeMat);
    blade.position.x = opts.radius * 0.46;
    blade.rotation.x = 0.52;
    pivot.add(blade);
    rotor.add(pivot);
  }
  group.add(rotor);

  const hitTarget = new THREE.Mesh(
    new THREE.BoxGeometry(boxW, boxW, opts.depth),
    new THREE.MeshBasicMaterial({ visible: false })
  );
  group.add(hitTarget);
  return { group, rotor, hitTarget };
}

/**
 * 构建带后置蜂窝出风口、IEC C14 三孔电源插座、U 型拉手与状态 LED 的冗余热插拔 PSU 电源模块。
 */
export function buildPSUModule(
  pool: TexturePool,
  psu: BlueprintPSUSpec,
  rearZ: number,
  grilleTex: THREE.CanvasTexture,
  showSilkscreen: boolean
): { group: THREE.Group; hitTarget: THREE.Mesh } {
  const group = new THREE.Group();
  const pw = psu.width_mm * MM_TO_UNIT;
  const ph = psu.height_mm * MM_TO_UNIT;
  const pd = 1.65;
  group.position.set(psu.x_mm * MM_TO_UNIT, psu.y_mm * MM_TO_UNIT, rearZ + pd / 2);

  // Galvanized steel PSU chassis
  const body = new THREE.Mesh(
    new THREE.BoxGeometry(pw, ph, pd),
    new THREE.MeshStandardMaterial({ color: 0x475569, metalness: 0.84, roughness: 0.32 })
  );
  group.add(body);

  // Rear honeycomb exhaust panel facing -Z
  const rearFace = new THREE.Mesh(
    new THREE.PlaneGeometry(pw * 0.94, ph * 0.88),
    new THREE.MeshStandardMaterial({ map: grilleTex, metalness: 0.5, roughness: 0.5 })
  );
  rearFace.rotation.y = Math.PI;
  rearFace.position.z = -pd / 2 - 0.006;
  group.add(rearFace);

  // IEC C14 3-prong AC power socket recessed box on rear face
  const iecBox = new THREE.Mesh(
    new THREE.BoxGeometry(pw * 0.36, ph * 0.44, 0.05),
    new THREE.MeshStandardMaterial({ color: 0x0b0f17, roughness: 0.7 })
  );
  iecBox.position.set(-pw * 0.22, -ph * 0.08, -pd / 2 - 0.015);
  group.add(iecBox);

  const prongMat = new THREE.MeshStandardMaterial({ color: 0xe2e8f0, metalness: 0.95, roughness: 0.15 });
  for (const [px, py] of [
    [-0.055, -0.03],
    [0.055, -0.03],
    [0, 0.035],
  ]) {
    const prong = new THREE.Mesh(new THREE.BoxGeometry(0.016, 0.035, 0.045), prongMat);
    prong.position.set(-pw * 0.22 + px, -ph * 0.08 + py, -pd / 2 - 0.025);
    group.add(prong);
  }

  // Ergonomic U-shaped metal extraction bail handle + colored release latch
  const handleCol = new THREE.Color(psu.handle_color || "#0ea5e9");
  const latch = new THREE.Mesh(
    new THREE.BoxGeometry(pw * 0.14, ph * 0.56, 0.08),
    new THREE.MeshStandardMaterial({ color: handleCol, metalness: 0.3, roughness: 0.4 })
  );
  latch.position.set(pw * 0.34, 0, -pd / 2 - 0.04);
  group.add(latch);

  const bailCurve = new THREE.CatmullRomCurve3([
    new THREE.Vector3(pw * 0.12, ph * 0.24, -pd / 2),
    new THREE.Vector3(pw * 0.12, ph * 0.24, -pd / 2 - 0.14),
    new THREE.Vector3(pw * 0.12, -ph * 0.24, -pd / 2 - 0.14),
    new THREE.Vector3(pw * 0.12, -ph * 0.24, -pd / 2),
  ]);
  const bail = new THREE.Mesh(
    new THREE.TubeGeometry(bailCurve, 16, 0.018, 6, false),
    new THREE.MeshStandardMaterial({ color: 0xcbd5e1, metalness: 0.9, roughness: 0.2 })
  );
  group.add(bail);

  // Green AC OK LED
  const acLed = new THREE.Mesh(
    new THREE.SphereGeometry(0.024, 10, 10),
    new THREE.MeshStandardMaterial({ color: 0x22c55e, emissive: new THREE.Color(0x16a34a), emissiveIntensity: 1.4 })
  );
  acLed.position.set(pw * 0.34, ph * 0.34, -pd / 2 - 0.02);
  group.add(acLed);

  if (showSilkscreen) {
    const tagTex = createSilkscreenTagTexture(pool, psu.silkscreen || psu.label, {
      bg: "#0f172a",
      fg: "#f8fafc",
      accent: psu.handle_color || "#10b981",
    });
    const topTag = new THREE.Mesh(
      new THREE.PlaneGeometry(pw * 0.86, 0.28),
      new THREE.MeshBasicMaterial({ map: tagTex })
    );
    topTag.rotation.x = -Math.PI / 2;
    topTag.position.set(0, ph / 2 + 0.008, -pd * 0.18);
    group.add(topTag);
  }

  const hitTarget = new THREE.Mesh(
    new THREE.BoxGeometry(pw, ph, pd),
    new THREE.MeshBasicMaterial({ visible: false })
  );
  group.add(hitTarget);
  return { group, hitTarget };
}

/**
 * 构建带金属支架、水平扩展槽 PCIe 板卡与丝印标签的 PCIe Riser 扩展笼。
 */
export function buildPCIeRiserAssembly(
  pool: TexturePool,
  riser: BlueprintPCIeRiserSpec,
  showSilkscreen: boolean
): { group: THREE.Group; hitTarget: THREE.Mesh } {
  const group = new THREE.Group();
  const rw = riser.width_mm * MM_TO_UNIT;
  const rh = riser.height_mm * MM_TO_UNIT;
  const rd = riser.depth_mm * MM_TO_UNIT;
  group.position.set(riser.x_mm * MM_TO_UNIT, riser.y_mm * MM_TO_UNIT, riser.z_mm * MM_TO_UNIT);

  // Sheet-metal top & vertical riser PCB spine
  const metalMat = new THREE.MeshStandardMaterial({ color: 0x334155, metalness: 0.78, roughness: 0.35 });
  const spine = new THREE.Mesh(new THREE.BoxGeometry(0.03, rh, rd * 0.85), metalMat);
  spine.position.x = riser.side === "left" ? rw / 2 - 0.02 : -rw / 2 + 0.02;
  group.add(spine);

  const rearBracket = new THREE.Mesh(new THREE.BoxGeometry(rw, rh, 0.03), metalMat);
  rearBracket.position.z = -rd / 2 + 0.015;
  group.add(rearBracket);

  // Individual horizontal PCIe card slots & brackets inside the riser cage
  const slotCount = Math.max(1, riser.slots);
  for (let s = 0; s < slotCount; s++) {
    const sy = -rh * 0.34 + (rh * 0.68 * s) / Math.max(1, slotCount - 1);
    const cardPcb = new THREE.Mesh(
      new THREE.BoxGeometry(rw * 0.88, 0.022, rd * 0.86),
      new THREE.MeshStandardMaterial({ color: 0x0f2e26, metalness: 0.35, roughness: 0.6 })
    );
    cardPcb.position.set(0, sy, 0);
    group.add(cardPcb);

    const ventSlot = new THREE.Mesh(
      new THREE.BoxGeometry(rw * 0.82, 0.09, 0.036),
      new THREE.MeshStandardMaterial({ color: 0x0b0f17, metalness: 0.6, roughness: 0.4 })
    );
    ventSlot.position.set(0, sy, -rd / 2 - 0.008);
    group.add(ventSlot);
  }

  if (showSilkscreen) {
    const tagTex = createSilkscreenTagTexture(pool, riser.silkscreen || riser.label, {
      bg: "#111827",
      fg: "#e2e8f0",
      accent: "#a78bfa",
    });
    const topPlate = new THREE.Mesh(
      new THREE.PlaneGeometry(rw * 0.9, 0.26),
      new THREE.MeshBasicMaterial({ map: tagTex })
    );
    topPlate.rotation.x = -Math.PI / 2;
    topPlate.position.set(0, rh / 2 + 0.012, 0);
    group.add(topPlate);
  }

  const hitTarget = new THREE.Mesh(
    new THREE.BoxGeometry(rw, rh, rd),
    new THREE.MeshBasicMaterial({ visible: false })
  );
  group.add(hitTarget);
  return { group, hitTarget };
}

/**
 * 构建服务器后部物理 I/O 接口集群：RJ45 / QSFP28 网卡、iDRAC/iBMC/iLO 专用管理口、VGA 蓝口、USB 3.0 与串口。
 */
export function buildRearIOCluster(
  pool: TexturePool,
  rio: BlueprintRearIOSpec,
  rearZ: number,
  nicNodes: GraphNode[],
  showSilkscreen: boolean
): {
  group: THREE.Group;
  nicHits: Array<{ mesh: THREE.Object3D; nicNode?: GraphNode; portIndex: number }>;
  bmcHit?: THREE.Object3D;
} {
  const group = new THREE.Group();
  const nicHits: Array<{ mesh: THREE.Object3D; nicNode?: GraphNode; portIndex: number }> = [];

  const portCount = Math.max(1, Math.min(8, rio.nic_ports));
  const isQSFP = portCount >= 8 || (rio.nic_label ?? "").toUpperCase().includes("QSFP");
  const portW = isQSFP ? 0.16 : 0.14;
  const portH = 0.12;
  const portSpacing = isQSFP ? 0.18 : 0.16;
  const centerX = (rio.nic_x_mm ?? 45) * MM_TO_UNIT;
  const nicY = rio.nic_y_mm * MM_TO_UNIT;

  // Shielded NIC / OCP / FlexIO faceplate
  const cageW = portCount * portSpacing + 0.12;
  const cage = new THREE.Mesh(
    new THREE.BoxGeometry(cageW, portH + 0.08, 0.08),
    new THREE.MeshStandardMaterial({ color: 0x334155, metalness: 0.84, roughness: 0.28 })
  );
  cage.position.set(centerX, nicY, rearZ + 0.02);
  group.add(cage);

  for (let p = 0; p < portCount; p++) {
    const px = centerX + (p - (portCount - 1) / 2) * portSpacing;
    const active = p < nicNodes.length;
    const jack = new THREE.Mesh(
      new THREE.BoxGeometry(portW, portH, 0.1),
      new THREE.MeshStandardMaterial({ color: 0x0b0f17, metalness: 0.7, roughness: 0.35 })
    );
    jack.position.set(px, nicY, rearZ - 0.015);
    group.add(jack);

    // Link & activity LED pips above each port
    const led = new THREE.Mesh(
      new THREE.BoxGeometry(0.032, 0.018, 0.02),
      new THREE.MeshStandardMaterial({
        color: active ? 0x22c55e : 0x1e293b,
        emissive: new THREE.Color(active ? 0x16a34a : 0x000000),
        emissiveIntensity: active ? 1.2 : 0,
      })
    );
    led.position.set(px - 0.03, nicY + portH * 0.36, rearZ - 0.068);
    group.add(led);

    nicHits.push({ mesh: jack, nicNode: nicNodes[p], portIndex: p });
  }

  if (showSilkscreen && rio.nic_label) {
    const lblTex = createSilkscreenTagTexture(pool, rio.nic_label, {
      bg: "#0b0f17",
      fg: "#bae6fd",
      accent: "#0284c7",
    });
    const lbl = new THREE.Mesh(new THREE.PlaneGeometry(cageW * 0.9, 0.14), new THREE.MeshBasicMaterial({ map: lblTex }));
    lbl.rotation.y = Math.PI;
    lbl.position.set(centerX, nicY + portH + 0.08, rearZ - 0.02);
    group.add(lbl);
  }

  let bmcHit: THREE.Object3D | undefined;
  if (rio.idrac_or_bmc) {
    const bx = rio.idrac_or_bmc.x_mm * MM_TO_UNIT;
    const by = rio.idrac_or_bmc.y_mm * MM_TO_UNIT;
    const bmcJack = new THREE.Mesh(
      new THREE.BoxGeometry(0.16, 0.14, 0.12),
      new THREE.MeshStandardMaterial({ color: 0x0284c7, metalness: 0.75, roughness: 0.3 })
    );
    bmcJack.position.set(bx, by, rearZ - 0.015);
    group.add(bmcJack);
    bmcHit = bmcJack;

    if (showSilkscreen) {
      const bTex = createSilkscreenTagTexture(pool, rio.idrac_or_bmc.label || "BMC", {
        bg: "#0b0f17",
        fg: "#fda4af",
        accent: "#e11d48",
      });
      const bLbl = new THREE.Mesh(new THREE.PlaneGeometry(0.42, 0.13), new THREE.MeshBasicMaterial({ map: bTex }));
      bLbl.rotation.y = Math.PI;
      bLbl.position.set(bx, by + 0.15, rearZ - 0.02);
      group.add(bLbl);
    }
  }

  // Blue 15-pin VGA D-Sub connector
  if (rio.vga) {
    const vx = rio.vga.x_mm * MM_TO_UNIT;
    const vy = rio.vga.y_mm * MM_TO_UNIT;
    const vga = new THREE.Mesh(
      new THREE.BoxGeometry(0.24, 0.11, 0.09),
      new THREE.MeshStandardMaterial({ color: 0x1d4ed8, metalness: 0.5, roughness: 0.35 })
    );
    vga.position.set(vx, vy, rearZ - 0.015);
    group.add(vga);
  }

  // Dual stacked USB 3.0 blue ports
  const usbCount = rio.usb_count ?? 2;
  if (usbCount > 0 && rio.vga) {
    const ux = (rio.vga.x_mm - 26) * MM_TO_UNIT;
    const uy = rio.vga.y_mm * MM_TO_UNIT;
    const usbStack = new THREE.Mesh(
      new THREE.BoxGeometry(0.15, 0.15, 0.1),
      new THREE.MeshStandardMaterial({ color: 0x64748b, metalness: 0.85, roughness: 0.25 })
    );
    usbStack.position.set(ux, uy, rearZ - 0.012);
    group.add(usbStack);
    const tongue = new THREE.Mesh(
      new THREE.BoxGeometry(0.1, 0.03, 0.02),
      new THREE.MeshStandardMaterial({ color: 0x0284c7 })
    );
    tongue.position.set(ux, uy, rearZ - 0.064);
    group.add(tongue);
  }

  return { group, nicHits, bmcHit };
}
