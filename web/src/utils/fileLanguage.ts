export type EditorLangId =
  | "auto"
  | "yaml"
  | "json"
  | "toml"
  | "ini"
  | "nginx"
  | "shell"
  | "dockerfile"
  | "powershell"
  | "python"
  | "go"
  | "javascript"
  | "typescript"
  | "cpp"
  | "rust"
  | "sql"
  | "html"
  | "css"
  | "xml"
  | "markdown"
  | "protobuf"
  | "diff"
  | "plain";

export const EDITOR_LANG_OPTIONS: Array<{ id: Exclude<EditorLangId, "auto">; label: string }> = [
  { id: "yaml", label: "YAML" },
  { id: "json", label: "JSON" },
  { id: "toml", label: "TOML" },
  { id: "ini", label: "INI / Conf / Systemd" },
  { id: "nginx", label: "Nginx" },
  { id: "shell", label: "Shell / Bash" },
  { id: "dockerfile", label: "Dockerfile" },
  { id: "powershell", label: "PowerShell" },
  { id: "python", label: "Python" },
  { id: "go", label: "Go" },
  { id: "typescript", label: "TypeScript" },
  { id: "javascript", label: "JavaScript" },
  { id: "cpp", label: "C / C++ / CUDA" },
  { id: "rust", label: "Rust" },
  { id: "sql", label: "SQL" },
  { id: "html", label: "HTML" },
  { id: "css", label: "CSS" },
  { id: "xml", label: "XML / SVG" },
  { id: "markdown", label: "Markdown" },
  { id: "protobuf", label: "Protobuf" },
  { id: "diff", label: "Diff / Patch" },
  { id: "plain", label: "纯文本" },
];

export function detectLanguageFromPath(
  filePath: string,
  contentSample = ""
): Exclude<EditorLangId, "auto"> {
  const norm = filePath.replace(/\\/g, "/").toLowerCase();
  const base = norm.split("/").pop() || "";

  if (base === "dockerfile" || base === "containerfile" || base.endsWith(".dockerfile")) {
    return "dockerfile";
  }
  if (base === "nginx.conf" || norm.includes("/nginx/")) {
    return "nginx";
  }
  if (base === "go.mod" || base.endsWith(".go")) {
    return "go";
  }
  if (base === "cargo.toml" || base === "pyproject.toml" || base.endsWith(".toml")) {
    return "toml";
  }
  if (
    base === "makefile" ||
    base.endsWith(".sh") ||
    base.endsWith(".bash") ||
    base.endsWith(".zsh") ||
    base === ".bashrc" ||
    base.endsWith(".zshrc") ||
    base === ".profile" ||
    base === ".bash_profile"
  ) {
    return "shell";
  }

  const ext = base.includes(".") ? base.split(".").pop() || "" : "";
  switch (ext) {
    case "yml":
    case "yaml":
      return "yaml";
    case "json":
    case "jsonc":
    case "jsonl":
      return "json";
    case "ini":
    case "conf":
    case "cfg":
    case "cnf":
    case "env":
    case "service":
    case "socket":
    case "timer":
    case "target":
    case "mount":
    case "path":
    case "sources":
    case "list":
    case "repo":
    case "properties":
    case "sysctl":
    case "rules":
    case "desktop":
      return "ini";
    case "ps1":
    case "psm1":
    case "psd1":
      return "powershell";
    case "py":
    case "pyi":
    case "pyw":
      return "python";
    case "ts":
    case "tsx":
    case "mts":
    case "cts":
      return "typescript";
    case "js":
    case "jsx":
    case "mjs":
    case "cjs":
      return "javascript";
    case "c":
    case "h":
    case "cc":
    case "cpp":
    case "cxx":
    case "hpp":
    case "hh":
    case "cu":
    case "cuh":
      return "cpp";
    case "rs":
      return "rust";
    case "sql":
      return "sql";
    case "html":
    case "htm":
    case "vue":
    case "svelte":
      return "html";
    case "css":
    case "scss":
    case "less":
      return "css";
    case "xml":
    case "svg":
    case "plist":
    case "xacro":
      return "xml";
    case "md":
    case "mdx":
    case "markdown":
      return "markdown";
    case "proto":
      return "protobuf";
    case "diff":
    case "patch":
      return "diff";
    case "log":
    case "txt":
      return "plain";
  }

  const firstLine = contentSample.split("\n", 1)[0]?.trim() || "";
  if (firstLine.startsWith("#!")) {
    if (firstLine.includes("python")) return "python";
    if (firstLine.includes("node") || firstLine.includes("deno") || firstLine.includes("bun")) {
      return "javascript";
    }
    if (firstLine.includes("sh") || firstLine.includes("bash") || firstLine.includes("zsh")) {
      return "shell";
    }
  }
  const trimmed = contentSample.trimStart();
  if ((trimmed.startsWith("{") && trimmed.includes('":')) || (trimmed.startsWith("[") && trimmed.includes('"'))) {
    return "json";
  }
  if (firstLine.startsWith("[") && firstLine.endsWith("]") && !firstLine.includes('"')) {
    return "ini";
  }
  if (base.startsWith(".") || norm.startsWith("/etc/")) {
    return "ini";
  }
  return "plain";
}
