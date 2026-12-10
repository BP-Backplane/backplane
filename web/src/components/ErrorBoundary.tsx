import { Component, type ErrorInfo, type ReactNode } from "react";
import { AlertTriangle, RotateCcw } from "lucide-react";

interface ErrorBoundaryProps {
  children: ReactNode;
  title?: string;
  onBack?: () => void;
  backLabel?: string;
}

interface ErrorBoundaryState {
  hasError: boolean;
  error: Error | null;
}

/**
 * ErrorBoundary prevents a runtime exception inside an async/data-driven tab
 * from crashing React's root tree into a blank dark screen.
 */
export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { hasError: false, error: null };

  static getDerivedStateFromError(error: Error): ErrorBoundaryState {
    return { hasError: true, error };
  }

  componentDidCatch(error: Error, info: ErrorInfo): void {
    console.error("[Backplane UI ErrorBoundary]", error, info.componentStack);
  }

  handleReset = () => {
    this.setState({ hasError: false, error: null });
  };

  render(): ReactNode {
    if (!this.state.hasError) {
      return this.props.children;
    }
    const msg = this.state.error?.message || "页面渲染发生未知异常";
    return (
      <div className="rounded-xl border border-red-500/35 bg-zinc-900/80 p-5 text-xs text-zinc-200">
        <div className="flex items-start gap-3">
          <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0 text-red-400" />
          <div className="min-w-0 flex-1 space-y-2">
            <div className="text-sm font-semibold text-red-200">
              {this.props.title || "当前面板渲染异常"}
            </div>
            <p className="break-all font-mono text-[13px] text-zinc-400">{msg}</p>
            <div className="flex flex-wrap items-center gap-2 pt-1">
              <button
                type="button"
                onClick={this.handleReset}
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-200 hover:bg-sky-500/25"
              >
                <RotateCcw className="h-3.5 w-3.5" />
                重新渲染
              </button>
              {this.props.onBack && (
                <button
                  type="button"
                  onClick={() => {
                    this.handleReset();
                    this.props.onBack?.();
                  }}
                  className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-600"
                >
                  {this.props.backLabel || "返回"}
                </button>
              )}
            </div>
          </div>
        </div>
      </div>
    );
  }
}
