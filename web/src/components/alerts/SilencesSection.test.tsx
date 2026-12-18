// @vitest-environment jsdom
import { act, createElement, type ComponentProps } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import type { AlertSilenceView } from "../../types/backplane";
import {
  SilencesSection,
  localInputToUnix,
  nextZonedWeekdayOccurrence,
  parseScopeList,
  parseTimeString,
  recurSummary,
  unixToLocalInput,
  wallToUnix,
  zonedOffsetSeconds,
  type SilenceDraft,
  type SilencePreviewResult,
} from "./SilencesSection";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function silence(partial: Partial<AlertSilenceView> = {}): AlertSilenceView {
  return {
    id: "sil_1",
    name: "窗口A",
    reason: "升级",
    node_ids: ["n1"],
    rule_types: ["cpu_high"],
    starts_at_unix: 1700000000,
    ends_at_unix: 1700003600,
    state: "active",
    ...partial,
  };
}

function render(props: Partial<ComponentProps<typeof SilencesSection>> = {}) {
  const container = document.createElement("div");
  let root: Root | null = createRoot(container);
  const onCreate = vi.fn(async (): Promise<boolean> => true);
  const onDelete = vi.fn();
  const onPreview = vi.fn(async (): Promise<SilencePreviewResult | null> => ({
    nodes: [{ node_id: "n1", hostname: "host-n1", group: "" }],
    rule_types: ["cpu_high"],
    events: [],
  }));
  const all = {
    silences: [silence()],
    loading: false,
    canManage: true,
    creating: false,
    deletingId: null,
    onCreate,
    onDelete,
    onRefresh: vi.fn(),
    onPreview,
    ...props,
  };
  act(() => {
    root!.render(createElement(SilencesSection, all));
  });
  return {
    container,
    onCreate: all.onCreate as Mock,
    onDelete: all.onDelete as Mock,
    onPreview: all.onPreview as Mock,
    unmount() {
      act(() => root?.unmount());
      root = null;
    },
  };
}

function buttons(container: HTMLElement): HTMLButtonElement[] {
  return Array.from(container.querySelectorAll("button"));
}

function buttonByText(container: HTMLElement, text: string): HTMLButtonElement {
  const btn = buttons(container).find((b) => b.textContent?.includes(text));
  if (!btn) throw new Error(`button not found: ${text}`);
  return btn;
}

async function flush() {
  await act(async () => {
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  });
}

describe("SilencesSection helpers", () => {
  it("parseScopeList 去空去重（逗号/分号/空白分隔）", () => {
    expect(parseScopeList("n1, n2；n1\nn3 ")).toEqual(["n1", "n2", "n3"]);
    expect(parseScopeList("  ")).toEqual([]);
  });

  it("unix/localInput 往返一致（datetime-local 仅分钟精度，取整分边界）", () => {
    const unix = 1700000040; // 整分边界：1700000040 % 60 === 0
    expect(localInputToUnix(unixToLocalInput(unix))).toBe(unix);
    expect(localInputToUnix("")).toBe(0);
    expect(localInputToUnix("not-a-date")).toBe(0);
  });

  it("zonedOffsetSeconds / wallToUnix 时区换算（Asia/Shanghai = UTC+8）", () => {
    expect(zonedOffsetSeconds("Asia/Shanghai", 1700000000)).toBe(8 * 3600);
    expect(zonedOffsetSeconds("UTC", 1700000000)).toBe(0);
    // 2023-11-14 02:00 Asia/Shanghai = 2023-11-13 18:00 UTC。
    expect(wallToUnix("Asia/Shanghai", 2023, 11, 14, 2, 0)).toBe(1699898400);
    expect(wallToUnix("UTC", 2023, 11, 14, 0, 0)).toBe(1699920000);
  });

  it("nextZonedWeekdayOccurrence 确定性：锚点后最近的目标星期时刻", () => {
    // 1700000000 = 2023-11-14T22:13:20Z（周二）。下一个周二 00:00 UTC = 11-21。
    expect(nextZonedWeekdayOccurrence("UTC", 1700000000, 2, 0, 0)).toBe(1700524800);
    // 锚点恰为周二 00:00，当天 02:00 即为结果（含相等语义：锚点已是目标时刻时返回锚点）。
    expect(nextZonedWeekdayOccurrence("UTC", 1699920000, 2, 2, 0)).toBe(1699927200);
    expect(nextZonedWeekdayOccurrence("UTC", 1699927200, 2, 2, 0)).toBe(1699927200);
    // 周日（weekday 0）：2023-11-19 00:00 UTC。
    expect(nextZonedWeekdayOccurrence("UTC", 1700000000, 0, 0, 0)).toBe(1700352000);
    // 时区敏感：Asia/Shanghai 周二 02:00 = UTC 周一 18:00。
    expect(nextZonedWeekdayOccurrence("Asia/Shanghai", 1700000000, 2, 2, 0)).toBe(1700503200);
  });

  it("parseTimeString HH:MM 解析与越界拒绝", () => {
    expect(parseTimeString("02:30")).toEqual({ hour: 2, minute: 30 });
    expect(parseTimeString(" 9:5 ")).toBe(null);
    expect(parseTimeString("24:00")).toBe(null);
    expect(parseTimeString("12:60")).toBe(null);
  });

  it("recurSummary 周期摘要文本", () => {
    expect(recurSummary(silence({ recur: "weekly", recur_weekday: "mon", recur_hour: 2, recur_minute: 0, recur_timezone: "Asia/Shanghai" }))).toBe(
      "每周重复：周一 02:00（Asia/Shanghai）"
    );
    expect(recurSummary(silence())).toBe("");
  });
});

describe("SilencesSection", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  afterEach(() => {
    document.body.innerHTML = "";
  });

  it("渲染列表与状态徽标（生效中/未开始/已结束）", () => {
    const { container, unmount } = render({
      silences: [
        silence({ id: "a", state: "active" }),
        silence({ id: "b", name: "窗口B", state: "scheduled" }),
        silence({ id: "c", name: "窗口C", state: "expired" }),
      ],
    });
    expect(container.textContent).toContain("窗口A");
    expect(container.textContent).toContain("窗口B");
    expect(container.textContent).toContain("窗口C");
    expect(container.textContent).toContain("生效中");
    expect(container.textContent).toContain("未开始");
    expect(container.textContent).toContain("已结束");
    expect(container.textContent).toContain("节点: n1");
    expect(container.textContent).toContain("CPU 高负载");
    unmount();
  });

  it("空列表显示占位", () => {
    const { container, unmount } = render({ silences: [] });
    expect(container.textContent).toContain("暂无维护窗口");
    unmount();
  });

  it("预览按钮以归一化 draft 调用 onPreview 并展示结果", async () => {
    const { container, onPreview, unmount } = render();
    const nameInput = container.querySelector('input[placeholder*="r730"]') as HTMLInputElement;
    const reasonInput = container.querySelector('input[placeholder*="机房割接"]') as HTMLInputElement;
    const nodeInput = container.querySelector('input[placeholder="n1, n2"]') as HTMLInputElement;
    act(() => {
      // React 受控输入：直接设值 + 派发 input 事件。
      const setValue = (el: HTMLInputElement, value: string) => {
        const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
        setter.call(el, value);
        el.dispatchEvent(new Event("input", { bubbles: true }));
      };
      setValue(nameInput, "  窗口X  ");
      setValue(reasonInput, "  割接  ");
      setValue(nodeInput, "n1, n1, n2");
    });
    act(() => {
      buttonByText(container, "预览影响范围").click();
    });
    await flush();
    expect(onPreview).toHaveBeenCalledTimes(1);
    const draft = onPreview.mock.calls[0][0] as SilenceDraft;
    expect(draft.name).toBe("窗口X");
    expect(draft.reason).toBe("割接");
    expect(draft.node_ids).toEqual(["n1", "n2"]);
    expect(draft.ends_at_unix).toBeGreaterThan(draft.starts_at_unix);
    expect(container.textContent).toContain("预览结果");
    expect(container.textContent).toContain("host-n1");
    unmount();
  });

  it("创建按钮提交 draft，成功后重置表单", async () => {
    const { container, onCreate, unmount } = render();
    const nameInput = container.querySelector('input[placeholder*="r730"]') as HTMLInputElement;
    const reasonInput = container.querySelector('input[placeholder*="机房割接"]') as HTMLInputElement;
    const nodeInput = container.querySelector('input[placeholder="n1, n2"]') as HTMLInputElement;
    act(() => {
      const setValue = (el: HTMLInputElement, value: string) => {
        const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
        setter.call(el, value);
        el.dispatchEvent(new Event("input", { bubbles: true }));
      };
      setValue(nameInput, "窗口Y");
      setValue(reasonInput, "维护");
      setValue(nodeInput, "n9");
    });
    act(() => {
      buttonByText(container, "创建静默窗口").click();
    });
    await flush();
    expect(onCreate).toHaveBeenCalledTimes(1);
    const draft = onCreate.mock.calls[0][0] as SilenceDraft;
    expect(draft.name).toBe("窗口Y");
    expect(draft.node_ids).toEqual(["n9"]);
    // 成功后表单重置。
    expect(nameInput.value).toBe("");
    unmount();
  });

  it("创建失败（onCreate 返回 false）不重置表单", async () => {
    const { container, onCreate, unmount } = render({ onCreate: vi.fn(async () => false) });
    const nameInput = container.querySelector('input[placeholder*="r730"]') as HTMLInputElement;
    act(() => {
      const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
      setter.call(nameInput, "窗口Z");
      nameInput.dispatchEvent(new Event("input", { bubbles: true }));
      // 原因与节点也需填写才能提交。
      const reasonInput = container.querySelector('input[placeholder*="机房割接"]') as HTMLInputElement;
      setter.call(reasonInput, "r");
      reasonInput.dispatchEvent(new Event("input", { bubbles: true }));
      const nodeInput = container.querySelector('input[placeholder="n1, n2"]') as HTMLInputElement;
      setter.call(nodeInput, "n1");
      nodeInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    act(() => {
      buttonByText(container, "创建静默窗口").click();
    });
    await flush();
    expect(onCreate).toHaveBeenCalledTimes(1);
    expect(nameInput.value).toBe("窗口Z");
    unmount();
  });

  it("提前结束按钮调用 onDelete", () => {
    const { container, onDelete, unmount } = render();
    act(() => {
      buttonByText(container, "提前结束").click();
    });
    expect(onDelete).toHaveBeenCalledTimes(1);
    expect((onDelete.mock.calls[0][0] as AlertSilenceView).id).toBe("sil_1");
    unmount();
  });

  it("viewer 只读：无创建表单与删除按钮", () => {
    const { container, unmount } = render({ canManage: false });
    expect(container.textContent).not.toContain("新建维护窗口");
    expect(buttons(container).some((b) => b.textContent?.includes("提前结束"))).toBe(false);
    expect(container.textContent).toContain("窗口A");
    unmount();
  });

  it("loading 且无数据显示加载占位", () => {
    const { container, unmount } = render({ loading: true, silences: [] });
    expect(container.textContent).toContain("正在加载维护窗口");
    unmount();
  });

  it("开启每周重复后提交 draft 携带周期字段（时长换算窗口）", async () => {
    const { container, onCreate, unmount } = render();
    const nameInput = container.querySelector('input[placeholder*="r730"]') as HTMLInputElement;
    const reasonInput = container.querySelector('input[placeholder*="机房割接"]') as HTMLInputElement;
    const nodeInput = container.querySelector('input[placeholder="n1, n2"]') as HTMLInputElement;
    const recurCheckbox = container.querySelector('input[type="checkbox"]') as HTMLInputElement;
    expect(recurCheckbox).toBeTruthy();
    act(() => {
      const setValue = (el: HTMLInputElement, value: string) => {
        const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
        setter.call(el, value);
        el.dispatchEvent(new Event("input", { bubbles: true }));
      };
      setValue(nameInput, "周期维护");
      setValue(reasonInput, "每周补丁");
      setValue(nodeInput, "n1");
      recurCheckbox.click(); // 开启每周重复。
    });
    // 周期表单出现：星期/时刻/时区/时长。
    expect(container.textContent).toContain("每周重复维护窗口");
    const timeInput = container.querySelector('input[type="time"]') as HTMLInputElement;
    act(() => {
      const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")!.set!;
      setter.call(timeInput, "03:15");
      timeInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    act(() => {
      buttonByText(container, "创建静默窗口").click();
    });
    await flush();
    expect(onCreate).toHaveBeenCalledTimes(1);
    const draft = onCreate.mock.calls[0][0] as SilenceDraft;
    expect(draft.recur).toBe("weekly");
    expect(draft.recur_weekday).toBe("mon"); // 默认周一。
    expect(draft.recur_hour).toBe(3);
    expect(draft.recur_minute).toBe(15);
    expect(draft.recur_timezone).toBeTruthy();
    expect(draft.ends_at_unix - draft.starts_at_unix).toBe(2 * 3600); // 默认时长 2 小时。
    unmount();
  });

  it("周期窗口在列表行展示重复摘要", () => {
    const { container, unmount } = render({
      silences: [silence({ recur: "weekly", recur_weekday: "fri", recur_hour: 1, recur_minute: 5, recur_timezone: "UTC" })],
    });
    expect(container.textContent).toContain("每周重复：周五 01:05（UTC）");
    unmount();
  });
});
