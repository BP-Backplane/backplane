import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import * as THREE from "three";
import { OrbitControls } from "three/examples/jsm/controls/OrbitControls.js";
import { RoomEnvironment } from "three/examples/jsm/environments/RoomEnvironment.js";
import { GLTFLoader } from "three/examples/jsm/loaders/GLTFLoader.js";
import {
  Box,
  Cpu,
  Eye,
  EyeOff,
  Flame,
  Layers,
  Loader2,
  Network,
  RefreshCw,
  RotateCcw,
  Sparkles,
  Tag,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type { GPUDynamicMetric, GraphNode, NodeRecord, NodeTopologyResponse } from "../types/backplane";
import type { BlueprintMatchResponse, HardwareBlueprint3D } from "../types/blueprint";
import { isAppleSocTopology } from "../utils/layout";
import {
  buildParametricFallbackBlueprint,
  mapGPUsToBlueprintSlots,
  resolveAcceleratorGlbAssetPath,
  resolveAcceleratorHeatsinkGlbAssetPath,
} from "../utils/blueprintFallback";
import {
  MM_TO_UNIT,
  buildBoardFeature,
  buildCPUHeatsink,
  buildDIMMModule,
  buildHotSwapFanModule,
  buildPCIeRiserAssembly,
  buildPSUModule,
  buildRearIOCluster,
} from "../utils/server3DParts";
import {
  TexturePool,
  createAcceleratorBaseboardTexture,
  createBrushedMetalTexture,
  createDriveCaddyFaceTexture,
  createFrontEarTexture,
  createGPUShroudTexture,
  createHoneycombGrilleTexture,
  createMotherboardPCBTexture,
  createSilkscreenTagTexture,
} from "../utils/server3DTextures";
import { formatBytes, heatToColor } from "../utils/thermal";
import { useConsoleRole } from "./ConsoleAuth";

type LidMode = "xray" | "open" | "closed";
type CameraPreset = "iso" | "front" | "rear" | "top" | "left" | "right";

interface InspectablePayload {
  id: string;
  kind: string;
  title: string;
  subtitle?: string;
  accent?: string;
  graphNode?: GraphNode;
  gpuMetric?: GPUDynamicMetric;
}

interface HardwareTwin3DProps {
  node: NodeRecord;
  topo: NodeTopologyResponse;
  showHeatmap: boolean;
  showPeerLinks: boolean;
  uidActive?: boolean;
  onToggleHeatmap: () => void;
  onTogglePeerLinks: () => void;
  onOpenIssueModal?: () => void;
  onSwitchTo2D?: () => void;
}

// Vertical offset (scene units) between an SXM2 card model and its heatsink model.
const ACC_HEATSINK_LIFT = 3.15;

const glbBufferCache = new Map<string, Promise<ArrayBuffer>>();

function fetchGlbArrayBuffer(url: string): Promise<ArrayBuffer> {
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

function collectObjectTextures(root: THREE.Object3D, out: Set<THREE.Texture>) {
  root.traverse((obj) => {
    const mat = (obj as THREE.Mesh).material;
    const mats = Array.isArray(mat) ? mat : mat ? [mat] : [];
    for (const m of mats) {
      for (const val of Object.values(m)) {
        if (val && typeof val === "object" && (val as THREE.Texture).isTexture) {
          out.add(val as THREE.Texture);
        }
      }
    }
  });
}

function disposeObject3D(root: THREE.Object3D) {
  root.traverse((obj) => {
    const mesh = obj as THREE.Mesh;
    if (mesh.geometry) {
      mesh.geometry.dispose();
    }
    const mat = mesh.material;
    if (Array.isArray(mat)) {
      mat.forEach((m) => m.dispose());
    } else if (mat) {
      mat.dispose();
    }
  });
}

function presetCoordinates(preset: CameraPreset, bp: HardwareBlueprint3D): [number, number, number] {
  const span = Math.max(bp.chassis.width_mm, bp.chassis.depth_mm) * MM_TO_UNIT;
  const dist = span * 1.12;
  switch (preset) {
    case "front":
      return [0, bp.chassis.height_mm * MM_TO_UNIT * 0.55, dist];
    case "rear":
      return [0, bp.chassis.height_mm * MM_TO_UNIT * 0.55, -dist];
    case "top":
      return [0, dist * 1.08, 0.08];
    case "left":
      return [-dist, bp.chassis.height_mm * MM_TO_UNIT * 0.78, 0];
    case "right":
      return [dist, bp.chassis.height_mm * MM_TO_UNIT * 0.78, 0];
    case "iso":
    default:
      return [dist * 0.66, dist * 0.54, dist * 0.72];
  }
}

export function HardwareTwin3D({
  node,
  topo,
  showHeatmap,
  showPeerLinks,
  uidActive = false,
  onToggleHeatmap,
  onTogglePeerLinks,
  onOpenIssueModal,
  onSwitchTo2D,
}: HardwareTwin3DProps) {
  const role = useConsoleRole();
  const mountRef = useRef<HTMLDivElement | null>(null);

  const [matchResp, setMatchResp] = useState<BlueprintMatchResponse | null>(null);
  const [loadingBP, setLoadingBP] = useState(true);
  const [syncing, setSyncing] = useState(false);
  const [lidMode, setLidMode] = useState<LidMode>("xray");
  const [showSilkscreen, setShowSilkscreen] = useState(true);
  const [showAccHeatsink, setShowAccHeatsink] = useState(true);
  const [activePreset, setActivePreset] = useState<CameraPreset>("iso");
  const [selectedItem, setSelectedItem] = useState<InspectablePayload | null>(null);
  const [hoverInfo, setHoverInfo] = useState<{
    x: number;
    y: number;
    payload: InspectablePayload;
  } | null>(null);

  const controlsRef = useRef<OrbitControls | null>(null);
  const cameraRef = useRef<THREE.PerspectiveCamera | null>(null);
  const camAnimRef = useRef<{
    targetPos: THREE.Vector3;
    targetLook: THREE.Vector3;
    until: number;
  } | null>(null);

  const fetchBlueprint = useCallback(async () => {
    setLoadingBP(true);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(node.id)}/blueprint`);
      if (res.ok) {
        const data: BlueprintMatchResponse = await res.json();
        setMatchResp(data);
      }
    } catch {
      // Fall back cleanly to parametric 3D model
    } finally {
      setLoadingBP(false);
    }
  }, [node.id]);

  useEffect(() => {
    setSelectedItem(null);
    setHoverInfo(null);
    void fetchBlueprint();
  }, [fetchBlueprint]);

  const blueprint = useMemo<HardwareBlueprint3D>(() => {
    if (matchResp?.matched && matchResp.blueprint) {
      return matchResp.blueprint;
    }
    return buildParametricFallbackBlueprint(node, topo);
  }, [matchResp, node, topo]);

  const handleSyncBlueprints = async () => {
    setSyncing(true);
    try {
      const res = await fetch("/api/v1/blueprints/sync", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ repo_url: matchResp?.repo_url }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        toast.error(data.error || `蓝图库同步失败 (HTTP ${res.status})`);
        return;
      }
      toast.success(`已同步蓝图库（共 ${data.entry_count ?? 0} 款机型）`);
      glbBufferCache.clear();
      await fetchBlueprint();
    } catch (err) {
      toast.error(`蓝图库同步异常: ${String(err)}`);
    } finally {
      setSyncing(false);
    }
  };

  const applyCameraPreset = useCallback(
    (preset: CameraPreset) => {
      setActivePreset(preset);
      const [px, py, pz] = presetCoordinates(preset, blueprint);
      camAnimRef.current = {
        targetPos: new THREE.Vector3(px, py, pz),
        targetLook: new THREE.Vector3(0, 0, 0),
        until: performance.now() + 480,
      };
    },
    [blueprint]
  );

  const isMatched = Boolean(matchResp?.matched);
  const isAppleSocFallback = isAppleSocTopology(topo) && !loadingBP && !isMatched;

  // Build Three.js PBR studio scene + assemble refined CAD-grade server components
  useEffect(() => {
    if (isAppleSocFallback) return;
    const container = mountRef.current;
    if (!container) return;

    const width = Math.max(320, container.clientWidth);
    const height = Math.max(360, container.clientHeight);
    const texPool = new TexturePool();

    const renderer = new THREE.WebGLRenderer({ antialias: true, alpha: false, powerPreference: "high-performance" });
    renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, 2));
    renderer.setSize(width, height);
    renderer.setClearColor(0x080b10, 1);
    renderer.toneMapping = THREE.ACESFilmicToneMapping;
    renderer.toneMappingExposure = 1.18;
    container.innerHTML = "";
    container.appendChild(renderer.domElement);

    // Offline procedural studio environment reflections for brushed aluminum, copper, steel & gold
    const pmrem = new THREE.PMREMGenerator(renderer);
    const envRT = pmrem.fromScene(new RoomEnvironment(), 0.04);

    const scene = new THREE.Scene();
    scene.environment = envRT.texture;
    scene.environmentIntensity = 0.68;
    scene.fog = new THREE.FogExp2(0x080b10, 0.022);

    const camera = new THREE.PerspectiveCamera(36, width / height, 0.05, 100);
    const [ix, iy, iz] = presetCoordinates("iso", blueprint);
    camera.position.set(ix, iy, iz);
    cameraRef.current = camera;

    const controls = new OrbitControls(camera, renderer.domElement);
    controls.enableDamping = true;
    controls.dampingFactor = 0.08;
    controls.enablePan = true;
    controls.minDistance = 1.5;
    controls.maxDistance = 24;
    controls.minPolarAngle = 0.02;
    controls.maxPolarAngle = Math.PI - 0.02;
    controls.target.set(0, 0, 0);
    controls.update();
    controlsRef.current = controls;

    // Three-point studio rig complementing RoomEnvironment
    scene.add(new THREE.AmbientLight(0xdbeafe, 0.45));
    const keyLight = new THREE.DirectionalLight(0xffffff, 1.35);
    keyLight.position.set(7, 11, 9);
    scene.add(keyLight);
    const rimLight = new THREE.DirectionalLight(0x38bdf8, 0.72);
    rimLight.position.set(-8, 5, -9);
    scene.add(rimLight);
    const fillLight = new THREE.DirectionalLight(0x94a3b8, 0.42);
    fillLight.position.set(0, -7, 3);
    scene.add(fillLight);

    const cw = blueprint.chassis.width_mm * MM_TO_UNIT;
    const ch = blueprint.chassis.height_mm * MM_TO_UNIT;
    const cd = blueprint.chassis.depth_mm * MM_TO_UNIT;
    const grid = new THREE.GridHelper(Math.max(12, cd * 1.85), 28, 0x263447, 0x141b26);
    grid.position.y = -ch / 2 - 0.14;
    scene.add(grid);

    const serverRoot = new THREE.Group();
    scene.add(serverRoot);

    let disposed = false;
    const glbTextures = new Set<THREE.Texture>();
    const interactiveMeshes: THREE.Object3D[] = [];
    const spinningFans: THREE.Object3D[] = [];
    const uidLeds: THREE.MeshStandardMaterial[] = [];

    const registerInspectable = (obj: THREE.Object3D, payload: InspectablePayload) => {
      obj.userData.inspectable = payload;
      interactiveMeshes.push(obj);
    };

    const accentHex = blueprint.chassis.accent_color || "#38bdf8";
    const metalTex = createBrushedMetalTexture(texPool, "#2b3340", 0.09);
    const darkSteelTex = createBrushedMetalTexture(texPool, "#1d2430", 0.07);
    const grilleTex = createHoneycombGrilleTexture(texPool, "#1d2430");

    // 1. Optional external GLB shell (if provided in Backplane-Blueprint)
    if (blueprint.optional_glb) {
      const loader = new GLTFLoader();
      const assetPath = `${blueprint.id.replace(/\/+$/, "")}/${blueprint.optional_glb.replace(/^\/+/, "")}`;
      fetchGlbArrayBuffer(`/api/v1/blueprints/item/${assetPath}`)
        .then((buf) => {
          if (disposed) return;
          loader.parse(
            buf.slice(0),
            "",
            (gltf) => {
              if (disposed) {
                const tmp = new Set<THREE.Texture>();
                collectObjectTextures(gltf.scene, tmp);
                tmp.forEach((t) => t.dispose());
                disposeObject3D(gltf.scene);
                return;
              }
              collectObjectTextures(gltf.scene, glbTextures);
              gltf.scene.scale.setScalar(MM_TO_UNIT);
              serverRoot.add(gltf.scene);
            },
            () => {}
          );
        })
        .catch(() => {});
    }

    // 2. Chassis Tray, Side Rails, Detailed Front Rack Ears (LCD/Power/USB/VGA) & Lid Modes
    const basePlate = new THREE.Mesh(
      new THREE.BoxGeometry(cw, 0.04, cd),
      new THREE.MeshStandardMaterial({ map: darkSteelTex, metalness: 0.78, roughness: 0.36 })
    );
    basePlate.position.set(0, -ch / 2 + 0.02, 0);
    serverRoot.add(basePlate);

    // Side rack slide rails (outer metallic tracks)
    const railMat = new THREE.MeshStandardMaterial({ color: 0x64748b, metalness: 0.88, roughness: 0.24 });
    for (const side of [-1, 1]) {
      const rail = new THREE.Mesh(new THREE.BoxGeometry(0.035, ch * 0.34, cd * 0.94), railMat);
      rail.position.set(side * (cw / 2 + 0.018), -ch * 0.1, -0.1);
      serverRoot.add(rail);
    }

    // Front Left & Right Rack Ears with procedural LCD / Power / USB / VGA textures
    const earW = 0.22;
    const earD = 0.14;
    const leftEarTex = createFrontEarTexture(texPool, {
      side: "left",
      spec: blueprint.chassis.front_ear_left,
      accentColor: accentHex,
      hostname: node.host.hostname,
      fallbackLabel: blueprint.brand,
    });
    const rightEarTex = createFrontEarTexture(texPool, {
      side: "right",
      spec: blueprint.chassis.front_ear_right,
      accentColor: accentHex,
      hostname: node.host.hostname,
      fallbackLabel: blueprint.model,
    });

    const earSideMat = new THREE.MeshStandardMaterial({ map: metalTex, metalness: 0.82, roughness: 0.3 });
    for (const [side, tex] of [
      [-1, leftEarTex],
      [1, rightEarTex],
    ] as const) {
      const faceMat = new THREE.MeshStandardMaterial({ map: tex, metalness: 0.45, roughness: 0.38 });
      const ear = new THREE.Mesh(new THREE.BoxGeometry(earW, ch, earD), [
        earSideMat,
        earSideMat,
        earSideMat,
        earSideMat,
        faceMat, // +Z front face
        earSideMat,
      ]);
      ear.position.set(side * (cw / 2 + earW / 2), 0, cd / 2 - earD / 2 + 0.02);
      serverRoot.add(ear);
    }

    // Upper front honeycomb intake grille for 4U AI servers (above lower 2.5" bays)
    if (blueprint.chassis.u_height >= 4) {
      const upperGrille = new THREE.Mesh(
        new THREE.BoxGeometry(cw * 0.98, ch * 0.56, 0.04),
        new THREE.MeshStandardMaterial({ map: grilleTex, metalness: 0.55, roughness: 0.42 })
      );
      upperGrille.position.set(0, ch * 0.19, cd / 2 - 0.02);
      serverRoot.add(upperGrille);
    }

    // Front + Rear UID Locator LEDs
    const uidMat = new THREE.MeshStandardMaterial({
      color: uidActive ? 0x38bdf8 : 0x1e3a5f,
      emissive: new THREE.Color(uidActive ? 0x0ea5e9 : 0x0369a1),
      emissiveIntensity: uidActive ? 2.0 : 0.35,
    });
    uidLeds.push(uidMat);
    const frontUid = new THREE.Mesh(new THREE.SphereGeometry(0.032, 12, 12), uidMat);
    frontUid.position.set(cw / 2 + earW / 2, ch * 0.36, cd / 2 + 0.04);
    serverRoot.add(frontUid);
    const rearUid = new THREE.Mesh(new THREE.SphereGeometry(0.032, 12, 12), uidMat);
    rearUid.position.set(cw / 2 - 0.16, ch * 0.34, -cd / 2 - 0.02);
    serverRoot.add(rearUid);

    // Chassis top lid / enclosure depending on LidMode
    if (lidMode === "closed") {
      const topLid = new THREE.Mesh(
        new THREE.BoxGeometry(cw, 0.04, cd),
        new THREE.MeshStandardMaterial({ map: metalTex, metalness: 0.82, roughness: 0.32 })
      );
      topLid.position.set(0, ch / 2 - 0.02, 0);
      serverRoot.add(topLid);

      for (const side of [-1, 1]) {
        const sw = new THREE.Mesh(
          new THREE.BoxGeometry(0.04, ch, cd),
          new THREE.MeshStandardMaterial({ map: metalTex, metalness: 0.82, roughness: 0.32 })
        );
        sw.position.set(side * (cw / 2 - 0.02), 0, 0);
        serverRoot.add(sw);
      }

      // Rear bulkhead plate behind PSUs/Risers
      const rearPlate = new THREE.Mesh(
        new THREE.BoxGeometry(cw, ch, 0.025),
        new THREE.MeshStandardMaterial({ map: darkSteelTex, metalness: 0.78, roughness: 0.38 })
      );
      rearPlate.position.set(0, 0, -cd / 2 + 0.015);
      serverRoot.add(rearPlate);

      // Chassis model badge printed on top lid
      if (showSilkscreen) {
        const lidTag = createSilkscreenTagTexture(texPool, `${blueprint.display_name} · ${blueprint.form_factor}`, {
          bg: "#161e2c",
          fg: "#f8fafc",
          accent: accentHex,
        });
        const badge = new THREE.Mesh(
          new THREE.PlaneGeometry(cw * 0.56, 0.42),
          new THREE.MeshBasicMaterial({ map: lidTag })
        );
        badge.rotation.x = -Math.PI / 2;
        badge.position.set(0, ch / 2 + 0.005, cd * 0.16);
        serverRoot.add(badge);
      }
    } else if (lidMode === "xray") {
      const shellGeo = new THREE.BoxGeometry(cw, ch, cd);
      const shellMesh = new THREE.Mesh(
        shellGeo,
        new THREE.MeshPhysicalMaterial({
          color: 0x334155,
          metalness: 0.2,
          roughness: 0.12,
          transparent: true,
          opacity: 0.14,
          depthWrite: false,
        })
      );
      serverRoot.add(shellMesh);

      const edges = new THREE.LineSegments(
        new THREE.EdgesGeometry(shellGeo),
        new THREE.LineBasicMaterial({ color: 0x38bdf8, transparent: true, opacity: 0.36 })
      );
      serverRoot.add(edges);
    } else {
      // Open lid mode: side rails/low walls stay visible for spatial framing
      const wallMat = new THREE.MeshStandardMaterial({ map: darkSteelTex, metalness: 0.78, roughness: 0.38 });
      for (const side of [-1, 1]) {
        const sw = new THREE.Mesh(new THREE.BoxGeometry(0.035, ch * 0.55, cd), wallMat);
        sw.position.set(side * (cw / 2 - 0.018), -ch * 0.22, 0);
        serverRoot.add(sw);
      }
    }

    // 3. Front Hot-Swap Drive Bays with Textured Caddies & Bay Number Silkscreen
    const drives = topo.graph.nodes
      .filter((n) => n.kind === "DRIVE")
      .sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true }));

    if (blueprint.front_bays) {
      const fb = blueprint.front_bays;
      const totalBays = fb.cols * fb.rows;
      const sideMat = new THREE.MeshStandardMaterial({ color: 0x263040, metalness: 0.72, roughness: 0.38 });

      for (let i = 0; i < totalBays; i++) {
        const col = i % fb.cols;
        const row = Math.floor(i / fb.cols);
        const driveNode = drives[i];
        const bx = (fb.start_x_mm + col * (fb.bay_w_mm + fb.gap_x_mm)) * MM_TO_UNIT;
        const by = (fb.start_y_mm + row * (fb.bay_h_mm + fb.gap_y_mm)) * MM_TO_UNIT;
        const bz = fb.z_mm * MM_TO_UNIT;
        const bw = fb.bay_w_mm * MM_TO_UNIT;
        const bh = fb.bay_h_mm * MM_TO_UNIT;
        const bd = fb.bay_d_mm * MM_TO_UNIT;

        const isPopulated = Boolean(driveNode);
        const bayLabel = fb.bay_labels?.[i] ?? String(i);
        const faceTex = createDriveCaddyFaceTexture(texPool, {
          bayLabel,
          populated: isPopulated,
          transport: String(driveNode?.metadata?.transport ?? ""),
          latchStyle: fb.latch_style,
          modelShort: String(driveNode?.metadata?.model ?? ""),
        });
        const faceMat = new THREE.MeshStandardMaterial({ map: faceTex, metalness: 0.42, roughness: 0.4 });
        const sled = new THREE.Mesh(new THREE.BoxGeometry(bw, bh, bd), [
          sideMat,
          sideMat,
          sideMat,
          sideMat,
          faceMat, // +Z front caddy faceplate
          sideMat,
        ]);
        sled.position.set(bx, by, bz);
        serverRoot.add(sled);

        registerInspectable(sled, {
          id: driveNode?.id ?? `bay-${i}`,
          kind: isPopulated ? `物理磁盘 · 盘位 ${bayLabel}` : `空盘位 ${bayLabel}`,
          title: driveNode ? `${driveNode.name} (${String(driveNode.metadata?.model ?? "Disk")})` : `前部盘位 ${bayLabel}`,
          subtitle: isPopulated
            ? `${String(driveNode?.metadata?.transport ?? "SATA").toUpperCase()} · ${formatBytes(Number(driveNode?.metadata?.size_bytes ?? 0))}`
            : `${fb.form_factor}" 热插拔空托架`,
          accent: isPopulated ? "#10b981" : "#64748b",
          graphNode: driveNode,
        });
      }
    }

    // 4. Mid Hot-Swap Fan Wall (Hollow Shroud + 7-Blade Impeller + Top Silkscreen Plate)
    const fanSensors = (topo.sensors ?? []).filter((s) => s.kind === "fan");
    if (blueprint.fan_wall) {
      const fw = blueprint.fan_wall;
      const rows = Math.max(1, fw.rows ?? 1);
      const fanSpacing = fw.span_w_mm / Math.max(1, fw.count);
      const radius = (fw.diameter_mm * MM_TO_UNIT) / 2;
      const fDepth = fw.depth_mm * MM_TO_UNIT;

      for (let r = 0; r < rows; r++) {
        for (let i = 0; i < fw.count; i++) {
          const idx = r * fw.count + i;
          const fx = (-fw.span_w_mm / 2 + fanSpacing * (i + 0.5)) * MM_TO_UNIT;
          const fy =
            rows === 1
              ? fw.y_mm * MM_TO_UNIT
              : (fw.y_mm + (r === 0 ? -fw.diameter_mm * 0.54 : fw.diameter_mm * 0.54)) * MM_TO_UNIT;
          const fz = fw.z_mm * MM_TO_UNIT;
          const fanLabel = fw.labels?.[idx] ?? `FAN${idx + 1}`;

          const { group: fanGrp, rotor, hitTarget } = buildHotSwapFanModule(texPool, {
            x: fx,
            y: fy,
            z: fz,
            radius,
            depth: fDepth,
            label: fanLabel,
            tabColor: fw.tab_color || blueprint.chassis.handle_color || accentHex,
            showSilkscreen,
          });
          serverRoot.add(fanGrp);
          spinningFans.push(rotor);

          const fSensor = fanSensors[idx % Math.max(1, fanSensors.length)];
          registerInspectable(hitTarget, {
            id: `fan-${idx}`,
            kind: "热插拔系统风扇",
            title: fSensor?.name ? `${fanLabel} (${fSensor.name})` : fanLabel,
            subtitle: fSensor ? `${Math.round(fSensor.value)} ${fSensor.unit || "RPM"}` : "高静压双转子风墙模组",
            accent: "#38bdf8",
          });
        }
      }
    }

    // 5. High-Res PCB Motherboard Texture + Multi-Part CPUs, Color-Coded DIMMs, Board Features & PCIe Switches
    const mb = blueprint.motherboard;
    const mbW = mb.width_mm * MM_TO_UNIT;
    const mbD = mb.depth_mm * MM_TO_UNIT;
    const mbY = mb.y_mm * MM_TO_UNIT;
    const pcbTopTex = createMotherboardPCBTexture(texPool, blueprint, showSilkscreen);
    const pcbSideMat = new THREE.MeshStandardMaterial({ color: 0x09291f, roughness: 0.65 });
    const pcbTopMat = new THREE.MeshStandardMaterial({
      map: pcbTopTex,
      metalness: 0.28,
      roughness: 0.48,
    });
    const mbMesh = new THREE.Mesh(new THREE.BoxGeometry(mbW, 0.032, mbD), [
      pcbSideMat,
      pcbSideMat,
      pcbTopMat, // +Y top PCB face with full copper traces & official silkscreens!
      pcbSideMat,
      pcbSideMat,
      pcbSideMat,
    ]);
    mbMesh.position.set(mb.x_mm * MM_TO_UNIT, mbY, mb.z_mm * MM_TO_UNIT);
    serverRoot.add(mbMesh);

    const mbTopY = mbY + 0.016;
    const cpuNodes = topo.graph.nodes.filter((n) => n.kind === "CPU_SOCKET");
    mb.cpus.forEach((cpu, idx) => {
      const cpuNode = cpuNodes[idx];
      const { group: cpuGrp, hitTarget } = buildCPUHeatsink({
        ...cpu,
        y_mm: mb.y_mm + 1.6,
      });
      serverRoot.add(cpuGrp);

      registerInspectable(hitTarget, {
        id: cpuNode?.id ?? cpu.id,
        kind: "CPU 处理器与散热器",
        title: `${cpu.label} · ${node.host.cpu_model || "Processor"}`,
        subtitle: `${node.host.cpu_cores} 线程 · 铜管铝鳍散热模组`,
        accent: "#38bdf8",
        graphNode: cpuNode,
      });
    });

    // Map discovered DIMM nodes by exact silkscreen name first, then positional fallback
    const dimmNodes = topo.graph.nodes
      .filter((n) => n.kind === "DIMM_SLOT")
      .sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true }));
    const dimmByName = new Map<string, GraphNode>();
    for (const d of dimmNodes) {
      dimmByName.set(d.name.trim().toUpperCase(), d);
    }
    const usedDimmIds = new Set<string>();
    let dimmCursor = 0;

    mb.dimm_banks.forEach((bank) => {
      const len = bank.length_mm * MM_TO_UNIT;
      const pitch = bank.pitch_mm * MM_TO_UNIT;
      for (let s = 0; s < bank.slots; s++) {
        const slotLabel = bank.slot_labels?.[s];
        let dimmNode = slotLabel ? dimmByName.get(slotLabel.toUpperCase()) : undefined;
        if (dimmNode) {
          usedDimmIds.add(dimmNode.id);
        } else {
          while (dimmCursor < dimmNodes.length && usedDimmIds.has(dimmNodes[dimmCursor].id)) {
            dimmCursor++;
          }
          dimmNode = dimmNodes[dimmCursor++];
          if (dimmNode) usedDimmIds.add(dimmNode.id);
        }

        const populated = Boolean(dimmNode?.metadata?.populated);
        const offset = (s - (bank.slots - 1) / 2) * pitch;
        const dx = bank.orientation === "z" ? bank.x_mm * MM_TO_UNIT + offset : bank.x_mm * MM_TO_UNIT;
        const dz = bank.orientation === "x" ? bank.z_mm * MM_TO_UNIT + offset : bank.z_mm * MM_TO_UNIT;

        const { group: dimmGrp, hitTarget } = buildDIMMModule({
          x: dx,
          baseY: mbTopY,
          z: dz,
          length: len,
          orientation: bank.orientation,
          populated,
          latchColor: bank.latch_colors?.[s],
        });
        serverRoot.add(dimmGrp);

        registerInspectable(hitTarget, {
          id: dimmNode?.id ?? `${bank.id}-${s}`,
          kind: populated ? "DDR4 内存条 (已插槽)" : "DDR4 内存空槽",
          title: slotLabel ? `${slotLabel}${dimmNode && dimmNode.name !== slotLabel ? ` (${dimmNode.name})` : ""}` : dimmNode?.name || `${bank.id}#${s}`,
          subtitle: populated
            ? `${String(dimmNode?.metadata?.size ?? "RDIMM")} · ${String(dimmNode?.metadata?.speed ?? "")}`
            : "空闲内存通道",
          accent: populated ? "#0ea5e9" : "#64748b",
          graphNode: dimmNode,
        });
      }
    });

    // Motherboard physical features (PCH, PERC Mini, CMOS Battery, M.2 SSDs, OCP/NDC)
    for (const feat of mb.board_features ?? []) {
      const { group: featGrp, hitTarget } = buildBoardFeature(feat, mbTopY);
      serverRoot.add(featGrp);
      registerInspectable(hitTarget, {
        id: `feat-${feat.kind}-${feat.label}`,
        kind: "板载模块 / 控制器",
        title: feat.label,
        subtitle: feat.silkscreen ? `丝印: ${feat.silkscreen}` : undefined,
        accent: "#94a3b8",
      });
    }

    // PCIe Switches
    const switchNodes = topo.graph.nodes.filter((n) => n.kind === "PCIE_SWITCH");
    const switchCenters: THREE.Vector3[] = [];
    (mb.pcie_switches ?? []).forEach((sw, idx) => {
      const swNode = switchNodes[idx];
      const sx = sw.x_mm * MM_TO_UNIT;
      const sy = mbTopY + 0.14;
      const sz = sw.z_mm * MM_TO_UNIT;
      const swGrp = new THREE.Group();
      swGrp.position.set(sx, mbTopY, sz);
      const swBase = new THREE.Mesh(
        new THREE.BoxGeometry(sw.width_mm * MM_TO_UNIT, 0.08, sw.depth_mm * MM_TO_UNIT),
        new THREE.MeshStandardMaterial({ color: 0x92400e, metalness: 0.88, roughness: 0.25 })
      );
      swBase.position.y = 0.04;
      swGrp.add(swBase);
      for (let f = -3; f <= 3; f++) {
        const fin = new THREE.Mesh(
          new THREE.BoxGeometry(sw.width_mm * MM_TO_UNIT * 0.92, 0.18, 0.024),
          new THREE.MeshStandardMaterial({ color: 0xd97706, metalness: 0.9, roughness: 0.22 })
        );
        fin.position.set(0, 0.16, f * (sw.depth_mm * MM_TO_UNIT * 0.12));
        swGrp.add(fin);
      }
      serverRoot.add(swGrp);
      switchCenters.push(new THREE.Vector3(sx, sy + 0.14, sz));

      registerInspectable(swBase, {
        id: swNode?.id ?? sw.id,
        kind: "PCIe Switch 交换芯片",
        title: swNode?.name || sw.label,
        subtitle: sw.label,
        accent: "#f59e0b",
        graphNode: swNode,
      });
    });

    // 6. Accelerators (GPU / NPU Tray + Textured Shrouds + Live Heatmap + 3D Interconnects)
    const gpuNodes = topo.graph.nodes.filter((n) => n.kind === "GPU");
    const gpuMetrics = topo.gpu_metrics ?? [];
    if (blueprint.accelerators) {
      const acc = blueprint.accelerators;
      if (acc.layout === "sxm-baseboard" || acc.layout === "oam-baseboard") {
        const bbTex = createAcceleratorBaseboardTexture(texPool, acc, showSilkscreen);
        const bbSide = new THREE.MeshStandardMaterial({ color: 0x071b16, roughness: 0.65 });
        const bbTop = new THREE.MeshStandardMaterial({ map: bbTex, metalness: 0.32, roughness: 0.48 });
        const bb = new THREE.Mesh(new THREE.BoxGeometry(acc.width_mm * MM_TO_UNIT, 0.042, acc.depth_mm * MM_TO_UNIT), [
          bbSide,
          bbSide,
          bbTop,
          bbSide,
          bbSide,
          bbSide,
        ]);
        bb.position.set(acc.x_mm * MM_TO_UNIT, acc.y_mm * MM_TO_UNIT - 0.02, acc.z_mm * MM_TO_UNIT);
        serverRoot.add(bb);
      }

      const mappedSlots = mapGPUsToBlueprintSlots(acc.slots.length, gpuNodes, gpuMetrics);
      const populatedCardCenters: THREE.Vector3[] = [];
      const accGlbAssetPath = resolveAcceleratorGlbAssetPath(acc);
      const glbSlotTargets: Array<{
        card: THREE.Mesh;
        trim?: THREE.Mesh;
        gx: number;
        gy: number;
        gz: number;
        gw: number;
        gh: number;
        gd: number;
        heatAccent: string;
      }> = [];

      acc.slots.forEach((slot, i) => {
        const mapped = mappedSlots[i];
        const populated = Boolean(mapped?.gpuNode || mapped?.metric);
        const gx = slot.x_mm * MM_TO_UNIT;
        const gy = slot.y_mm * MM_TO_UNIT;
        const gz = slot.z_mm * MM_TO_UNIT;
        const gw = slot.width_mm * MM_TO_UNIT;
        const gh = slot.height_mm * MM_TO_UNIT;
        const gd = slot.depth_mm * MM_TO_UNIT;

        const heatAccent =
          populated && showHeatmap && mapped?.metric
            ? heatToColor(mapped.metric.temp_c)
            : populated
              ? accentHex
              : "#475569";

        const gpuTitle = mapped?.metric?.name || mapped?.gpuNode?.name || slot.label;
        const shroudTex = createGPUShroudTexture(texPool, {
          slotLabel: slot.label,
          modelName: populated ? gpuTitle : "OPEN SLOT",
          accentHex: heatAccent,
          tempC: mapped?.metric?.temp_c,
          utilPct: mapped?.metric?.util_gpu_pct,
          populated,
        });

        const sideMat = new THREE.MeshStandardMaterial({
          color: populated ? 0x1b2432 : 0x121620,
          metalness: populated ? 0.78 : 0.35,
          roughness: populated ? 0.3 : 0.72,
          transparent: !populated,
          opacity: populated ? 1 : 0.36,
        });
        const faceMat = new THREE.MeshStandardMaterial({
          map: shroudTex,
          metalness: populated ? 0.62 : 0.3,
          roughness: populated ? 0.32 : 0.72,
          emissive: new THREE.Color(populated && showHeatmap ? heatAccent : "#000000"),
          emissiveIntensity: populated && showHeatmap ? 0.16 : 0,
          transparent: !populated,
          opacity: populated ? 1 : 0.36,
        });

        const materials =
          slot.orientation === "vertical"
            ? [faceMat, faceMat, sideMat, sideMat, sideMat, sideMat]
            : [sideMat, sideMat, faceMat, sideMat, sideMat, sideMat];

        const card = new THREE.Mesh(new THREE.BoxGeometry(gw, gh, gd), materials);
        card.position.set(gx, gy, gz);
        serverRoot.add(card);

        let trim: THREE.Mesh | undefined;
        if (populated) {
          // Gold PCIe/OAM edge + copper accent strip
          trim = new THREE.Mesh(
            new THREE.BoxGeometry(gw * 0.88, 0.025, gd * 0.92),
            new THREE.MeshStandardMaterial({ color: 0xd4af37, metalness: 0.92, roughness: 0.22 })
          );
          trim.position.set(gx, gy - gh / 2 + 0.015, gz);
          serverRoot.add(trim);
          populatedCardCenters.push(new THREE.Vector3(gx, gy + gh / 2 + 0.06, gz));

          if (accGlbAssetPath && slot.orientation === "horizontal") {
            glbSlotTargets.push({ card, trim, gx, gy, gz, gw, gh, gd, heatAccent });
          }
        }

        registerInspectable(card, {
          id: mapped?.gpuNode?.id ?? `acc-${slot.index}`,
          kind: populated ? "加速卡 / NPU" : "加速卡空槽",
          title: `${gpuTitle} · ${slot.label}`,
          subtitle: mapped?.metric
            ? `${mapped.metric.temp_c}°C · 算力 ${mapped.metric.util_gpu_pct}% · ${mapped.metric.power_w}W`
            : populated
              ? "已识别加速设备"
              : "可用加速卡扩展槽位",
          accent: heatAccent,
          graphNode: mapped?.gpuNode,
          gpuMetric: mapped?.metric,
        });
      });

      if (accGlbAssetPath && glbSlotTargets.length > 0) {
        const accHeatsinkAssetPath = showAccHeatsink
          ? resolveAcceleratorHeatsinkGlbAssetPath(acc)
          : null;
        const loader = new GLTFLoader();
        const parseGlb = (url: string) =>
          fetchGlbArrayBuffer(url).then(
            (buf) =>
              new Promise<THREE.Group>((resolve, reject) => {
                loader.parse(
                  buf.slice(0),
                  "",
                  (gltf) => resolve(gltf.scene),
                  (err) => reject(err)
                );
              })
          );

        const cardPromise = parseGlb(`/api/v1/blueprints/item/${accGlbAssetPath}`);
        const heatsinkPromise = accHeatsinkAssetPath
          ? parseGlb(`/api/v1/blueprints/item/${accHeatsinkAssetPath}`).catch(() => null)
          : Promise.resolve(null);

        Promise.all([cardPromise, heatsinkPromise])
          .then(([cardTemplate, heatsinkTemplate]) => {
            if (disposed) {
              const tmp = new Set<THREE.Texture>();
              collectObjectTextures(cardTemplate, tmp);
              if (heatsinkTemplate) collectObjectTextures(heatsinkTemplate, tmp);
              tmp.forEach((t) => t.dispose());
              disposeObject3D(cardTemplate);
              if (heatsinkTemplate) disposeObject3D(heatsinkTemplate);
              return;
            }
            collectObjectTextures(cardTemplate, glbTextures);
            if (heatsinkTemplate) {
              collectObjectTextures(heatsinkTemplate, glbTextures);
            }

            const cardBox = new THREE.Box3().setFromObject(cardTemplate);
            const cardSize = cardBox.getSize(new THREE.Vector3());
            const cardCenter = cardBox.getCenter(new THREE.Vector3());
            const assembledMaxY = heatsinkTemplate
              ? Math.max(cardBox.max.y, new THREE.Box3().setFromObject(heatsinkTemplate).max.y + ACC_HEATSINK_LIFT)
              : cardBox.max.y;
            const assembledHeight = assembledMaxY - cardBox.min.y;

            const hitboxMat = new THREE.MeshBasicMaterial({
              transparent: true,
              opacity: 0,
              depthWrite: false,
              colorWrite: false,
            });

            for (const target of glbSlotTargets) {
              const oldMat = target.card.material;
              if (Array.isArray(oldMat)) {
                new Set(oldMat).forEach((m) => m.dispose());
              } else if (oldMat) {
                oldMat.dispose();
              }
              target.card.material = hitboxMat;
              if (target.trim) {
                target.trim.visible = false;
              }

              const rotate90 = target.gd > target.gw !== cardSize.z > cardSize.x;
              const effW = rotate90 ? cardSize.z : cardSize.x;
              const effD = rotate90 ? cardSize.x : cardSize.z;
              const uniformScale = Math.min(
                (target.gw * 0.96) / Math.max(effW, 1e-4),
                (target.gd * 0.98) / Math.max(effD, 1e-4)
              );

              const slotBottomY = target.gy - target.gh / 2;
              const scaledTotalH = Math.max(target.gh, assembledHeight * uniformScale);
              target.card.geometry.dispose();
              target.card.geometry = new THREE.BoxGeometry(target.gw, scaledTotalH, target.gd);
              target.card.position.set(target.gx, slotBottomY + scaledTotalH / 2, target.gz);

              const slotPivot = new THREE.Group();
              const cardClone = cardTemplate.clone(true);
              cardClone.position.set(-cardCenter.x, -cardBox.min.y, -cardCenter.z);
              slotPivot.add(cardClone);

              if (heatsinkTemplate) {
                const hsClone = heatsinkTemplate.clone(true);
                hsClone.position.set(-cardCenter.x, -cardBox.min.y + ACC_HEATSINK_LIFT, -cardCenter.z);
                slotPivot.add(hsClone);
              }

              if (rotate90) {
                slotPivot.rotation.y = Math.PI / 2;
              }
              slotPivot.scale.setScalar(uniformScale);
              slotPivot.position.set(target.gx, slotBottomY, target.gz);
              serverRoot.add(slotPivot);

              if (showHeatmap) {
                const heatPad = new THREE.Mesh(
                  new THREE.BoxGeometry(target.gw * 0.98, 0.016, target.gd * 0.98),
                  new THREE.MeshStandardMaterial({
                    color: target.heatAccent,
                    emissive: new THREE.Color(target.heatAccent),
                    emissiveIntensity: 0.72,
                    roughness: 0.35,
                    metalness: 0.2,
                    transparent: true,
                    opacity: 0.78,
                  })
                );
                heatPad.position.set(target.gx, slotBottomY + 0.008, target.gz);
                serverRoot.add(heatPad);
              }
            }
          })
          .catch(() => {});
      }

      if (showPeerLinks && populatedCardCenters.length >= 2) {
        const icKind = acc.interconnect || "pcie-switch";
        const linkColor = icKind === "hccs" ? 0xf59e0b : icKind === "nvlink" ? 0x10b981 : 0x38bdf8;
        const tubeMat = new THREE.MeshStandardMaterial({
          color: linkColor,
          emissive: new THREE.Color(linkColor),
          emissiveIntensity: 0.65,
          transparent: true,
          opacity: 0.88,
        });

        if (icKind === "pcie-switch" && switchCenters.length > 0) {
          populatedCardCenters.forEach((pt, idx) => {
            const swPt = switchCenters[idx % switchCenters.length];
            const mid = pt.clone().lerp(swPt, 0.5).add(new THREE.Vector3(0, 0.36, 0));
            const curve = new THREE.QuadraticBezierCurve3(pt, mid, swPt);
            serverRoot.add(new THREE.Mesh(new THREE.TubeGeometry(curve, 18, 0.022, 8, false), tubeMat));
          });
        } else {
          for (let i = 0; i < populatedCardCenters.length; i++) {
            const next = (i + 1) % populatedCardCenters.length;
            const p1 = populatedCardCenters[i];
            const p2 = populatedCardCenters[next];
            const mid = p1.clone().lerp(p2, 0.5).add(new THREE.Vector3(0, 0.24, 0));
            const curve = new THREE.QuadraticBezierCurve3(p1, mid, p2);
            serverRoot.add(new THREE.Mesh(new THREE.TubeGeometry(curve, 16, 0.022, 8, false), tubeMat));

            if (i + 4 < populatedCardCenters.length) {
              const pOpp = populatedCardCenters[i + 4];
              const oppMid = p1.clone().lerp(pOpp, 0.5).add(new THREE.Vector3(0, 0.36, 0));
              const oppCurve = new THREE.QuadraticBezierCurve3(p1, oppMid, pOpp);
              serverRoot.add(new THREE.Mesh(new THREE.TubeGeometry(oppCurve, 16, 0.02, 8, false), tubeMat));
            }
          }
        }
      }
    }

    // 7. Rear PCIe Riser Cages, Detailed PSUs (IEC C14 + Bail Handles) & Rear I/O Cluster
    for (const riser of blueprint.pcie_risers ?? []) {
      const { group: riserGrp, hitTarget } = buildPCIeRiserAssembly(texPool, riser, showSilkscreen);
      serverRoot.add(riserGrp);
      registerInspectable(hitTarget, {
        id: riser.id,
        kind: "PCIe Riser 扩展笼",
        title: riser.label,
        subtitle: riser.slot_labels?.join(" · ") || `${riser.slots} 个 PCIe 槽位`,
        accent: "#a78bfa",
      });
    }

    if (blueprint.rear_io) {
      const rio = blueprint.rear_io;
      const rearZ = -cd / 2;

      rio.psus.forEach((psu, idx) => {
        const { group: psuGrp, hitTarget } = buildPSUModule(texPool, psu, rearZ, grilleTex, showSilkscreen);
        serverRoot.add(psuGrp);
        registerInspectable(hitTarget, {
          id: `psu-${idx}`,
          kind: "热插拔冗余电源",
          title: `${psu.silkscreen || `PSU${idx + 1}`} · ${psu.label}`,
          subtitle: psu.wattage ? `额定 ${psu.wattage}W · 80PLUS Platinum` : "热插拔 CRPS 电源模块",
          accent: "#10b981",
        });
      });

      const nicNodes = topo.graph.nodes.filter((n) => n.kind === "NIC");
      const { group: ioGrp, nicHits, bmcHit } = buildRearIOCluster(texPool, rio, rearZ, nicNodes, showSilkscreen);
      serverRoot.add(ioGrp);
      for (const h of nicHits) {
        registerInspectable(h.mesh, {
          id: h.nicNode?.id ?? `rear-nic-${h.portIndex}`,
          kind: "后部物理网口",
          title: h.nicNode?.name || `NIC Port ${h.portIndex + 1}`,
          subtitle: String(h.nicNode?.metadata?.speed ?? h.nicNode?.metadata?.model ?? rio.nic_label ?? "以太网口"),
          accent: "#38bdf8",
          graphNode: h.nicNode,
        });
      }
      if (bmcHit) {
        registerInspectable(bmcHit, {
          id: "rear-bmc",
          kind: "带外管理口 (BMC)",
          title: rio.idrac_or_bmc?.label || "Dedicated BMC",
          subtitle: node.host.bmc?.ip ? `管理 IP: ${node.host.bmc.ip}` : "1GbE 专用带外管理端口",
          accent: "#fb7185",
        });
      }
    }

    // Interactive Raycaster (hover + click-to-inspect while distinguishing orbit drag)
    const raycaster = new THREE.Raycaster();
    const pointer = new THREE.Vector2();
    let downX = 0;
    let downY = 0;

    const pickAtEvent = (ev: PointerEvent): InspectablePayload | null => {
      const rect = renderer.domElement.getBoundingClientRect();
      pointer.x = ((ev.clientX - rect.left) / rect.width) * 2 - 1;
      pointer.y = -((ev.clientY - rect.top) / rect.height) * 2 + 1;
      raycaster.setFromCamera(pointer, camera);
      const hits = raycaster.intersectObjects(interactiveMeshes, false);
      if (hits.length === 0) return null;
      return (hits[0].object.userData.inspectable as InspectablePayload) ?? null;
    };

    const onPointerDown = (ev: PointerEvent) => {
      downX = ev.clientX;
      downY = ev.clientY;
    };

    const onPointerMove = (ev: PointerEvent) => {
      const rect = renderer.domElement.getBoundingClientRect();
      const hit = pickAtEvent(ev);
      if (hit) {
        renderer.domElement.style.cursor = "pointer";
        setHoverInfo({
          x: ev.clientX - rect.left,
          y: ev.clientY - rect.top,
          payload: hit,
        });
      } else {
        renderer.domElement.style.cursor = "grab";
        setHoverInfo(null);
      }
    };

    const onPointerUp = (ev: PointerEvent) => {
      if (Math.hypot(ev.clientX - downX, ev.clientY - downY) > 5) return;
      setSelectedItem(pickAtEvent(ev));
    };

    renderer.domElement.addEventListener("pointerdown", onPointerDown);
    renderer.domElement.addEventListener("pointermove", onPointerMove);
    renderer.domElement.addEventListener("pointerup", onPointerUp);

    const ro = new ResizeObserver(() => {
      if (!container) return;
      const w = Math.max(320, container.clientWidth);
      const h = Math.max(360, container.clientHeight);
      camera.aspect = w / h;
      camera.updateProjectionMatrix();
      renderer.setSize(w, h);
    });
    ro.observe(container);

    let rafId = 0;
    const animate = (now: number) => {
      rafId = requestAnimationFrame(animate);

      if (camAnimRef.current) {
        const { targetPos, targetLook, until } = camAnimRef.current;
        camera.position.lerp(targetPos, 0.16);
        controls.target.lerp(targetLook, 0.16);
        if (now >= until || camera.position.distanceTo(targetPos) < 0.03) {
          camera.position.copy(targetPos);
          controls.target.copy(targetLook);
          camAnimRef.current = null;
        }
      }

      for (const f of spinningFans) {
        f.rotation.z += 0.16;
      }

      if (uidActive) {
        const pulse = 1.0 + 0.9 * Math.sin(now * 0.01);
        for (const m of uidLeds) {
          m.emissiveIntensity = pulse;
        }
      }

      controls.update();
      renderer.render(scene, camera);
    };
    rafId = requestAnimationFrame(animate);

    return () => {
      disposed = true;
      cancelAnimationFrame(rafId);
      ro.disconnect();
      renderer.domElement.removeEventListener("pointerdown", onPointerDown);
      renderer.domElement.removeEventListener("pointermove", onPointerMove);
      renderer.domElement.removeEventListener("pointerup", onPointerUp);
      controls.dispose();
      texPool.disposeAll();
      glbTextures.forEach((t) => t.dispose());
      glbTextures.clear();
      envRT.dispose();
      pmrem.dispose();
      disposeObject3D(scene);
      renderer.dispose();
    };
  }, [
    blueprint,
    topo,
    node.host.hostname,
    node.host.cpu_model,
    node.host.cpu_cores,
    node.host.bmc?.ip,
    lidMode,
    showSilkscreen,
    showAccHeatsink,
    showHeatmap,
    showPeerLinks,
    uidActive,
    isAppleSocFallback,
  ]);

  if (isAppleSocFallback) {
    return (
      <div className="flex h-[560px] flex-col items-center justify-center gap-3 rounded-xl border border-zinc-800/90 bg-zinc-950/90 px-6 text-center">
        <Cpu className="h-9 w-9 text-sky-400" />
        <h3 className="text-sm font-semibold text-zinc-100">
          Apple Silicon 统一芯片架构暂不套用通用机架服务器 3D 兜底模型
        </h3>
        <p className="max-w-lg text-xs leading-relaxed text-zinc-400">
          当前节点（{node.host.cpu_model || node.host.hostname}）将 CPU、GPU 与统一内存集成于单芯片封装内，无服务器热插拔盘位、内存插槽与 PCIe 加速卡槽位。请在平面 SoC 拓扑视图查看芯片与外设结构，或在 Backplane-Blueprint 仓库为对应 Mac 机型补充专属 3D 蓝图。
        </p>
        {onSwitchTo2D && (
          <button
            type="button"
            onClick={onSwitchTo2D}
            className="bp-btn mt-1 inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/25"
          >
            切换到平面 SoC 拓扑
          </button>
        )}
      </div>
    );
  }

  return (
    <div className="space-y-3">
      {/* 3D Controls & Blueprint Status Bar */}
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-zinc-800/90 bg-zinc-900/70 px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <span
            className={clsx(
              "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[13px] font-medium",
              isMatched
                ? "border-sky-500/35 bg-sky-500/10 text-sky-300"
                : "border-zinc-700 bg-zinc-800/80 text-zinc-300"
            )}
          >
            <Box className="h-3 w-3" />
            {loadingBP
              ? "正在匹配 3D 蓝图..."
              : isMatched
                ? `已匹配官方蓝图: ${blueprint.display_name} (${blueprint.form_factor})`
                : `参数化 3D 模型 (${blueprint.form_factor})`}
          </span>

          {blueprint.subtitle && (
            <span className="hidden text-[13px] text-zinc-400 xl:inline">{blueprint.subtitle}</span>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <div className="flex items-center rounded-lg border border-zinc-800 bg-zinc-950 p-0.5 text-[13px]">
            {(
              [
                { id: "xray", label: "透视机壳", icon: Layers },
                { id: "open", label: "开盖内部", icon: Eye },
                { id: "closed", label: "合盖外观", icon: EyeOff },
              ] as const
            ).map((opt) => {
              const Icon = opt.icon;
              return (
                <button
                  key={opt.id}
                  type="button"
                  onClick={() => setLidMode(opt.id)}
                  className={clsx(
                    "bp-btn inline-flex items-center gap-1 rounded-md px-2 py-1 transition-colors",
                    lidMode === opt.id ? "bg-zinc-800 text-zinc-100" : "text-zinc-400 hover:text-zinc-200"
                  )}
                >
                  <Icon className="h-3 w-3" />
                  {opt.label}
                </button>
              );
            })}
          </div>

          <button
            type="button"
            onClick={() => setShowSilkscreen((v) => !v)}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[13px]",
              showSilkscreen
                ? "border-sky-500/40 bg-sky-500/10 text-sky-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400"
            )}
          >
            <Tag className="h-3 w-3" />
            丝印标注
          </button>

          {resolveAcceleratorHeatsinkGlbAssetPath(blueprint.accelerators) && (
            <button
              type="button"
              onClick={() => setShowAccHeatsink((v) => !v)}
              className={clsx(
                "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[13px]",
                showAccHeatsink
                  ? "border-sky-500/40 bg-sky-500/10 text-sky-300"
                  : "border-zinc-800 bg-zinc-950 text-zinc-400"
              )}
              title="切换显示/隐藏非 PCIe 加速卡散热器，查看裸卡核心与供电"
            >
              <Cpu className="h-3 w-3" />
              {showAccHeatsink ? "散热器: 开" : "散热器: 关"}
            </button>
          )}

          <button
            type="button"
            onClick={onToggleHeatmap}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[13px]",
              showHeatmap
                ? "border-amber-500/40 bg-amber-500/10 text-amber-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400"
            )}
          >
            <Flame className="h-3 w-3" />
            热力映射
          </button>

          <button
            type="button"
            onClick={onTogglePeerLinks}
            className={clsx(
              "bp-btn inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[13px]",
              showPeerLinks
                ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-300"
                : "border-zinc-800 bg-zinc-950 text-zinc-400"
            )}
          >
            <Network className="h-3 w-3" />
            卡间互联
          </button>

          {role === "admin" && (
            <button
              type="button"
              disabled={syncing}
              onClick={() => void handleSyncBlueprints()}
              title="从 Backplane-Blueprint Git 仓库拉取最新 3D 蓝图定义"
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-300 hover:border-zinc-700 disabled:opacity-50"
            >
              <RefreshCw className={clsx("h-3 w-3", syncing && "animate-spin")} />
              {syncing ? "同步中..." : "同步蓝图库"}
            </button>
          )}

          {!isMatched && onOpenIssueModal && (
            <button
              type="button"
              onClick={onOpenIssueModal}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-sky-300 hover:border-sky-500/40"
            >
              <Sparkles className="h-3 w-3" />
              导出蓝图适配模板
            </button>
          )}
        </div>
      </div>

      {/* 3D Viewport Container */}
      <div className="relative overflow-hidden rounded-xl border border-zinc-800/90 bg-[#080b10]">
        <div ref={mountRef} className="h-[600px] w-full select-none" />

        {/* Camera Angle Presets */}
        <div className="pointer-events-auto absolute left-3 top-3 flex flex-wrap items-center gap-1 rounded-lg border border-zinc-800/90 bg-zinc-950/85 p-1 backdrop-blur-sm">
          {(
            [
              { id: "iso", label: "斜视全景" },
              { id: "front", label: "正面盘位" },
              { id: "rear", label: "背面 IO" },
              { id: "top", label: "顶视主板" },
              { id: "left", label: "左侧" },
              { id: "right", label: "右侧" },
            ] as const
          ).map((p) => (
            <button
              key={p.id}
              type="button"
              onClick={() => applyCameraPreset(p.id)}
              className={clsx(
                "bp-btn rounded px-2 py-1 text-[13px] font-medium transition-colors",
                activePreset === p.id
                  ? "bg-sky-500/20 text-sky-300"
                  : "text-zinc-400 hover:bg-zinc-800/80 hover:text-zinc-200"
              )}
            >
              {p.label}
            </button>
          ))}
          <button
            type="button"
            onClick={() => applyCameraPreset("iso")}
            title="重置默认 3D 视角"
            className="bp-btn inline-flex items-center gap-1 rounded px-1.5 py-1 text-[13px] text-zinc-400 hover:bg-zinc-800/80 hover:text-zinc-200"
          >
            <RotateCcw className="h-3 w-3" />
          </button>
        </div>

        <div className="pointer-events-none absolute bottom-3 left-3 rounded-lg border border-zinc-800/80 bg-zinc-950/80 px-2.5 py-1 text-[13px] text-zinc-400 backdrop-blur-sm">
          左键拖拽 360° 旋转翻看 · 滚轮缩放查看主板丝印 · 右键拖拽平移 · 点击硬件查看详情
        </div>

        {loadingBP && (
          <div className="pointer-events-none absolute right-3 top-3 inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950/85 px-2.5 py-1 text-[13px] text-zinc-300">
            <Loader2 className="h-3 w-3 animate-spin text-sky-400" />
            载入蓝图...
          </div>
        )}

        {hoverInfo && (
          <div
            className="pointer-events-none absolute z-20 max-w-xs rounded-lg border border-zinc-700/90 bg-zinc-950/95 px-2.5 py-1.5 shadow-xl backdrop-blur"
            style={{
              left: Math.min(hoverInfo.x + 14, (mountRef.current?.clientWidth ?? 600) - 240),
              top: Math.max(12, hoverInfo.y - 12),
            }}
          >
            <div className="text-xs font-medium text-sky-400">{hoverInfo.payload.kind}</div>
            <div className="truncate text-xs font-semibold text-zinc-100">{hoverInfo.payload.title}</div>
            {hoverInfo.payload.subtitle && (
              <div className="truncate text-[13px] text-zinc-400">{hoverInfo.payload.subtitle}</div>
            )}
          </div>
        )}

        {selectedItem && (
          <div className="absolute right-3 top-12 z-20 max-h-[500px] w-80 overflow-y-auto rounded-xl border border-zinc-800 bg-zinc-950/95 p-4 shadow-2xl backdrop-blur">
            <div className="flex items-start justify-between gap-2 border-b border-zinc-800 pb-2.5">
              <div className="min-w-0">
                <span className="inline-flex items-center gap-1 rounded border border-zinc-700 bg-zinc-900 px-1.5 py-0.5 text-xs font-medium text-sky-300">
                  <Cpu className="h-3 w-3" />
                  {selectedItem.kind}
                </span>
                <h4 className="mt-1 truncate text-sm font-semibold text-zinc-100">{selectedItem.title}</h4>
                {selectedItem.subtitle && (
                  <p className="mt-0.5 text-xs text-zinc-400">{selectedItem.subtitle}</p>
                )}
              </div>
              <button
                type="button"
                onClick={() => setSelectedItem(null)}
                className="bp-btn shrink-0 rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {selectedItem.gpuMetric && (
              <div className="mt-3 space-y-1.5 rounded-lg border border-zinc-800 bg-zinc-900/70 p-2.5 text-xs tabular-nums">
                <div className="flex justify-between">
                  <span className="text-zinc-400">算力 / 显存</span>
                  <span className="text-zinc-100">
                    {selectedItem.gpuMetric.util_gpu_pct}% · {selectedItem.gpuMetric.mem_used_mb}/
                    {selectedItem.gpuMetric.mem_total_mb} MiB
                  </span>
                </div>
                <div className="flex justify-between">
                  <span className="text-zinc-400">温度 / 功耗</span>
                  <span className="text-zinc-100">
                    {selectedItem.gpuMetric.temp_c}°C · {selectedItem.gpuMetric.power_w}W
                  </span>
                </div>
                <div className="flex justify-between">
                  <span className="text-zinc-400">ECC 错误</span>
                  <span
                    className={
                      selectedItem.gpuMetric.ecc_uncorrected > 0 ? "text-rose-400" : "text-emerald-400"
                    }
                  >
                    {selectedItem.gpuMetric.ecc_corrected} / {selectedItem.gpuMetric.ecc_uncorrected}
                  </span>
                </div>
                {selectedItem.gpuMetric.interconnect && (
                  <div className="flex justify-between border-t border-zinc-800/70 pt-1.5">
                    <span className="text-zinc-400">
                      {selectedItem.gpuMetric.interconnect.protocol} 互联
                    </span>
                    <span className="text-emerald-300">
                      {selectedItem.gpuMetric.interconnect.active_links}/
                      {selectedItem.gpuMetric.interconnect.total_links} ·{" "}
                      {selectedItem.gpuMetric.interconnect.bandwidth_uni_gbs ?? "-"} GB/s
                    </span>
                  </div>
                )}
              </div>
            )}

            {selectedItem.graphNode?.metadata && (
              <div className="mt-3 space-y-1">
                <div className="text-[13px] font-medium text-zinc-400">硬件元数据</div>
                {Object.entries(selectedItem.graphNode.metadata).map(([k, v]) => (
                  <div
                    key={k}
                    className="flex items-baseline justify-between gap-4 border-b border-zinc-800/50 py-1 text-[13px]"
                  >
                    <span className="shrink-0 text-zinc-500">{k}</span>
                    <span className="break-all text-right font-mono text-zinc-300">
                      {typeof v === "object" ? JSON.stringify(v) : String(v)}
                    </span>
                  </div>
                ))}
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
