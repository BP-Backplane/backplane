// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ExecTargetType } from "../../types/backplane";
import { sameDirIdentity, useFileUploads } from "./useFileUploads";

// React 19 的 act 需要该环境标记，否则 react-dom 会告警。
(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

/** 最小 XMLHttpRequest 替身：只实现 useFileUploads 用到的接口。 */
class FakeXHR {
  static instances: FakeXHR[] = [];
  status = 0;
  responseText = "";
  method = "";
  url = "";
  upload: {
    onprogress: ((ev: { lengthComputable: boolean; loaded: number }) => void) | null;
  } = { onprogress: null };
  onload: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onabort: (() => void) | null = null;
  open(method: string, url: string) {
    this.method = method;
    this.url = url;
  }
  setRequestHeader() {}
  send() {
    FakeXHR.instances.push(this);
  }
  /** 模拟服务端响应并触发 onload。 */
  finish(status = 200) {
    this.status = status;
    this.onload?.();
  }
}

interface HarnessProps {
  nodeId: string;
  targetType: ExecTargetType;
  targetID: string;
  dirPath: string;
}

type UploadsApi = ReturnType<typeof useFileUploads>;

/** 挂载 hook 并允许随时改写 props（模拟节点/目标/目录切换）。 */
function renderHarness(initial: HarnessProps) {
  let current = initial;
  const refreshDir = vi.fn();
  const results: UploadsApi[] = [];
  const Harness = () => {
    results.push(
      useFileUploads({
        nodeId: current.nodeId,
        targetType: current.targetType,
        targetID: current.targetID,
        dirPath: current.dirPath,
        joinPath: (name: string) => `${current.dirPath}/${name}`,
        refreshDir,
      })
    );
    return null;
  };
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  act(() => {
    root!.render(createElement(Harness));
  });
  return {
    latest: (): UploadsApi => results[results.length - 1],
    refreshDir,
    setProps(next: Partial<HarnessProps>) {
      current = { ...current, ...next };
      act(() => {
        root!.render(createElement(Harness));
      });
    },
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function uploadFile(name = "a.txt"): File {
  return new File(["x"], name);
}

beforeEach(() => {
  FakeXHR.instances = [];
  vi.stubGlobal("XMLHttpRequest", FakeXHR);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("sameDirIdentity", () => {
  const base = { nodeId: "n1", targetType: "host" as ExecTargetType, targetID: "", dirPath: "/data" };
  it("全字段一致时返回 true", () => {
    expect(sameDirIdentity(base, { ...base })).toBe(true);
  });
  it("任一字段不同即返回 false", () => {
    expect(sameDirIdentity(base, { ...base, nodeId: "n2" })).toBe(false);
    expect(sameDirIdentity(base, { ...base, targetType: "docker" })).toBe(false);
    expect(sameDirIdentity(base, { ...base, targetID: "c1" })).toBe(false);
    expect(sameDirIdentity(base, { ...base, dirPath: "/other" })).toBe(false);
  });
});

describe("useFileUploads 上传完成后的目录刷新时机", () => {
  it("目标未变时上传完成刷新当前目录，请求使用发起时的目标参数", () => {
    const h = renderHarness({ nodeId: "n1", targetType: "host", targetID: "", dirPath: "/data" });
    act(() => {
      h.latest().uploadFiles([uploadFile()]);
    });
    expect(FakeXHR.instances).toHaveLength(1);
    const xhr = FakeXHR.instances[0];
    expect(xhr.method).toBe("POST");
    expect(xhr.url).toContain("/api/v1/nodes/n1/files/upload?");
    expect(xhr.url).toContain("target_type=host");
    expect(xhr.url).toContain("path=%2Fdata%2Fa.txt");
    act(() => {
      xhr.finish(200);
    });
    expect(h.refreshDir).toHaveBeenCalledTimes(1);
  });

  it("切换目录后旧上传完成不刷新当前视图", () => {
    const h = renderHarness({ nodeId: "n1", targetType: "host", targetID: "", dirPath: "/data" });
    act(() => {
      h.latest().uploadFiles([uploadFile()]);
    });
    h.setProps({ dirPath: "/other" });
    act(() => {
      FakeXHR.instances[0].finish(200);
    });
    expect(h.refreshDir).not.toHaveBeenCalled();
  });

  it("切换节点后旧上传完成不刷新", () => {
    const h = renderHarness({ nodeId: "n1", targetType: "host", targetID: "", dirPath: "/data" });
    act(() => {
      h.latest().uploadFiles([uploadFile()]);
    });
    h.setProps({ nodeId: "n2" });
    act(() => {
      FakeXHR.instances[0].finish(200);
    });
    expect(h.refreshDir).not.toHaveBeenCalled();
  });

  it("切换执行目标后旧上传完成不刷新，且在途请求仍用旧目标参数", () => {
    const h = renderHarness({ nodeId: "n1", targetType: "host", targetID: "", dirPath: "/data" });
    act(() => {
      h.latest().uploadFiles([uploadFile()]);
    });
    const xhr = FakeXHR.instances[0];
    h.setProps({ targetType: "docker", targetID: "c9" });
    // 请求已按发起时的 host 目标发出，不受切换影响
    expect(xhr.url).toContain("target_type=host");
    act(() => {
      xhr.finish(200);
    });
    expect(h.refreshDir).not.toHaveBeenCalled();
  });

  it("用户回到原目录后旧上传完成仍刷新", () => {
    const h = renderHarness({ nodeId: "n1", targetType: "host", targetID: "", dirPath: "/data" });
    act(() => {
      h.latest().uploadFiles([uploadFile()]);
    });
    h.setProps({ dirPath: "/other" });
    h.setProps({ dirPath: "/data" });
    act(() => {
      FakeXHR.instances[0].finish(200);
    });
    expect(h.refreshDir).toHaveBeenCalledTimes(1);
  });

  it("上传失败（非 2xx）不触发目录刷新", () => {
    const h = renderHarness({ nodeId: "n1", targetType: "host", targetID: "", dirPath: "/data" });
    act(() => {
      h.latest().uploadFiles([uploadFile()]);
    });
    act(() => {
      FakeXHR.instances[0].finish(500);
    });
    expect(h.refreshDir).not.toHaveBeenCalled();
    expect(h.latest().uploads[0].status).toBe("error");
  });
});