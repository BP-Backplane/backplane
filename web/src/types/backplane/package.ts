export interface PkgOSInfo {
  id: string;
  id_like?: string;
  version_id?: string;
  codename?: string;
  pretty_name?: string;
  arch: string;
  is_pve?: boolean;
  has_ubuntu_ports?: boolean;
}

export interface PkgSourceEntry {
  line: number;
  format: string;
  enabled: boolean;
  section?: string;
  name?: string;
  types: string[];
  options?: string;
  uris: string[];
  suites: string[];
  components?: string[];
  signed_by?: string;
  raw?: string;
}

export interface PkgSourceFile {
  path: string;
  name: string;
  format: string;
  is_main: boolean;
  exists: boolean;
  can_delete: boolean;
  content: string;
  entries: PkgSourceEntry[];
}

export interface PkgMirrorPreset {
  id: string;
  name: string;
  host: string;
  description: string;
  supports_tls: boolean;
  supports_proxmox?: boolean;
}

export interface PkgDiagnostic {
  line?: number;
  severity: "error" | "warning" | string;
  message: string;
}

export interface PkgCapabilities {
  can_create_file: boolean;
  can_delete_file: boolean;
  new_file_formats?: string[];
  supports_security_opt: boolean;
  supports_deb_src: boolean;
  supports_enterprise: boolean;
  supports_template: boolean;
  supports_protocol: boolean;
}

export interface PkgSourcesSnapshot {
  manager: string;
  manager_label: string;
  update_cmd: string;
  available_managers: string[];
  supported: boolean;
  unsupported_msg?: string;
  os: PkgOSInfo;
  files: PkgSourceFile[];
  active_mirrors: string[];
  presets: PkgMirrorPreset[];
  capabilities: PkgCapabilities;
}

export interface PkgPlannedFileChange {
  path: string;
  action: "update" | "create" | "unchanged" | string;
  before_content: string;
  after_content: string;
  changed: boolean;
  summary?: string;
}

export interface PkgMirrorPlan {
  changes: PkgPlannedFileChange[];
  warnings?: string[];
}
