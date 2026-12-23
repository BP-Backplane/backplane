export type ExecTargetType = "host" | "lxc" | "docker";

export interface ExecTarget {
  type: ExecTargetType;
  id: string;
  name: string;
  engine: string;
  status: string;
  pid?: number;
  os?: string;
  ip?: string;
  image?: string;
  default?: boolean;
}

export interface FileEntry {
  name: string;
  path: string;
  size: number;
  mode: string;
  mode_octal: string;
  win_attrs?: string;
  mod_time_unix: number;
  is_dir: boolean;
  is_symlink?: boolean;
  link_target?: string;
  owner?: string;
  group?: string;
}

export interface FileListResult {
  target_type: ExecTargetType;
  target_id?: string;
  path: string;
  parent?: string;
  separator: string;
  perm_model?: "unix" | "windows";
  roots?: string[];
  entries: FileEntry[];
}

export interface WindowsFileAttributes {
  readonly: boolean;
  hidden: boolean;
  system: boolean;
  archive: boolean;
}

export type WindowsACEType = "allow" | "deny";
export type WindowsACERights = "full" | "modify" | "read_exec" | "read" | "write" | "custom";
export type WindowsACEInheritance = "this_only" | "subfolders_files" | "subfolders" | "files";

export interface WindowsACE {
  principal: string;
  sid?: string;
  type: WindowsACEType;
  rights: WindowsACERights;
  mask?: number;
  inherited: boolean;
  inheritance?: WindowsACEInheritance;
}

export interface WindowsFileSecurity {
  path: string;
  is_dir: boolean;
  filesystem?: string;
  supports_acl?: boolean;
  read_only_volume?: boolean;
  owner: string;
  group?: string;
  inherit_acl: boolean;
  attributes: WindowsFileAttributes;
  entries: WindowsACE[];
}

export interface FileReadResult {
  path: string;
  size: number;
  mode_octal?: string;
  content: string;
  is_binary: boolean;
  truncated?: boolean;
}
