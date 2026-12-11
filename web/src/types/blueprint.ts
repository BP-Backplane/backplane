export interface BlueprintMatchRules {
  vendors: string[];
  products: string[];
  boards?: string[];
}

export interface BlueprintFrontEarSpec {
  has_lcd?: boolean;
  has_idrac_usb?: boolean;
  has_uid?: boolean;
  has_power_btn?: boolean;
  has_vga?: boolean;
  usb_count?: number;
  label?: string;
}

export interface BlueprintChassisSpec {
  width_mm: number;
  height_mm: number;
  depth_mm: number;
  u_height: number;
  accent_color?: string;
  handle_color?: string;
  bezel_style?: string;
  ear_label?: string;
  front_lcd?: boolean;
  front_ear_left?: BlueprintFrontEarSpec;
  front_ear_right?: BlueprintFrontEarSpec;
  optional_glb?: string;
}

export interface BlueprintFrontBaysSpec {
  form_factor: "3.5" | "2.5" | string;
  cols: number;
  rows: number;
  start_x_mm: number;
  start_y_mm: number;
  bay_w_mm: number;
  bay_h_mm: number;
  bay_d_mm: number;
  gap_x_mm: number;
  gap_y_mm: number;
  z_mm: number;
  latch_style?: string;
  bay_labels?: string[];
}

export interface BlueprintFanWallSpec {
  count: number;
  diameter_mm: number;
  depth_mm: number;
  z_mm: number;
  y_mm: number;
  span_w_mm: number;
  rows?: number;
  tab_color?: string;
  labels?: string[];
}

export interface BlueprintCPUPlacement {
  id: string;
  label: string;
  x_mm: number;
  y_mm: number;
  z_mm: number;
  size_mm: number;
  heatsink_h_mm: number;
  heatpipes?: number;
}

export interface BlueprintDIMMBankSpec {
  id: string;
  cpu_index: number;
  x_mm: number;
  z_mm: number;
  slots: number;
  pitch_mm: number;
  length_mm: number;
  orientation: "z" | "x";
  slot_labels?: string[];
  latch_colors?: string[];
}

export interface BlueprintPCIeSwitchSpec {
  id: string;
  label: string;
  x_mm: number;
  z_mm: number;
  width_mm: number;
  depth_mm: number;
}

export interface BlueprintBoardFeatureSpec {
  kind: "pch" | "perc" | "cmos" | "idsdm" | "ndc" | "ocp" | "m2" | string;
  label: string;
  silkscreen?: string;
  x_mm: number;
  z_mm: number;
  width_mm: number;
  depth_mm: number;
  height_mm?: number;
}

export interface BlueprintMotherboardSpec {
  width_mm: number;
  depth_mm: number;
  x_mm: number;
  y_mm: number;
  z_mm: number;
  color?: string;
  board_silkscreen?: string;
  cpus: BlueprintCPUPlacement[];
  dimm_banks: BlueprintDIMMBankSpec[];
  pcie_switches?: BlueprintPCIeSwitchSpec[];
  board_features?: BlueprintBoardFeatureSpec[];
}

export interface BlueprintAcceleratorSlot {
  index: number;
  label: string;
  x_mm: number;
  y_mm: number;
  z_mm: number;
  width_mm: number;
  height_mm: number;
  depth_mm: number;
  orientation: "horizontal" | "vertical";
}

export interface BlueprintAcceleratorsSpec {
  layout: "sxm-baseboard" | "oam-baseboard" | "pcie-fhfl" | string;
  x_mm: number;
  y_mm: number;
  z_mm: number;
  width_mm: number;
  depth_mm: number;
  interconnect?: "nvlink" | "hccs" | "pcie-switch" | string;
  model_glb?: string;
  heatsink_glb?: string;
  baseboard_silkscreen?: string;
  slots: BlueprintAcceleratorSlot[];
}

export interface BlueprintPCIeRiserSpec {
  id: string;
  label: string;
  silkscreen?: string;
  side: "left" | "center" | "right" | string;
  x_mm: number;
  y_mm: number;
  z_mm: number;
  slots: number;
  slot_labels?: string[];
  orientation: "horizontal" | "vertical";
  width_mm: number;
  height_mm: number;
  depth_mm: number;
}

export interface BlueprintPSUSpec {
  label: string;
  silkscreen?: string;
  x_mm: number;
  y_mm: number;
  width_mm: number;
  height_mm: number;
  wattage?: number;
  handle_color?: string;
}

export interface BlueprintRearIOSpec {
  psus: BlueprintPSUSpec[];
  nic_ports: number;
  nic_x_mm?: number;
  nic_y_mm: number;
  nic_label?: string;
  ocp_bay?: { x_mm: number; y_mm: number; width_mm: number; height_mm: number; label?: string };
  idrac_or_bmc?: { x_mm: number; y_mm: number; label?: string };
  vga?: { x_mm: number; y_mm: number };
  serial?: { x_mm: number; y_mm: number };
  usb_count?: number;
}

export interface HardwareBlueprint3D {
  schema_version: string;
  id: string;
  category: string;
  brand: string;
  model: string;
  display_name: string;
  subtitle?: string;
  form_factor: string;
  optional_glb?: string;
  match: BlueprintMatchRules;
  chassis: BlueprintChassisSpec;
  front_bays?: BlueprintFrontBaysSpec;
  fan_wall?: BlueprintFanWallSpec;
  motherboard: BlueprintMotherboardSpec;
  accelerators?: BlueprintAcceleratorsSpec;
  pcie_risers?: BlueprintPCIeRiserSpec[];
  rear_io?: BlueprintRearIOSpec;
}

export interface BlueprintCatalogEntry {
  id: string;
  path: string;
  category: string;
  brand: string;
  model: string;
  display_name: string;
  form_factor: string;
  vendors: string[];
  products: string[];
  boards?: string[];
}

export interface BlueprintMatchResponse {
  matched: boolean;
  source: "synced" | "builtin" | "none" | string;
  repo_url: string;
  synced_at_unix?: number;
  entry?: BlueprintCatalogEntry;
  blueprint?: HardwareBlueprint3D;
}
