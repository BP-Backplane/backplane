import { Suspense, lazy } from "react";
import { Loader2 } from "lucide-react";
import type { FileReadResult } from "../../types/backplane";

const LazyFileEditorModal = lazy(() =>
  import("../FileEditorModal").then((m) => ({ default: m.FileEditorModal }))
);

export function FileEditorModalLazy({
  file,
  saving,
  onSave,
  onDownload,
  onClose,
}: {
  file: FileReadResult;
  saving: boolean;
  onSave: (content: string) => Promise<boolean>;
  onDownload: (path: string) => void;
  onClose: () => void;
}) {
  return (
    <Suspense
      fallback={
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm">
          <div className="flex items-center gap-2 rounded-xl border border-zinc-800 bg-[#141418] px-5 py-3 text-xs text-zinc-300">
            <Loader2 className="h-4 w-4 animate-spin text-sky-400" />
            <span>正在加载代码编辑器...</span>
          </div>
        </div>
      }
    >
      <LazyFileEditorModal
        file={file}
        saving={saving}
        onSave={onSave}
        onDownload={onDownload}
        onClose={onClose}
      />
    </Suspense>
  );
}