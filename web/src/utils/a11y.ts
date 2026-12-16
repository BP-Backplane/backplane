/**
 * 无障碍（键盘导航 / ARIA）纯函数助手。
 *
 * CustomSelect 等下拉组件的“索引步进”逻辑抽到这里，便于 vitest 单测，
 * 也方便其他列表型控件复用同一套行为。
 */

/**
 * 列表项键盘导航的步进索引计算。
 *
 * - `ArrowDown` / `ArrowUp`：循环滚动（末尾回绕到开头、开头回绕到末尾）；
 * - `Home` / `End`：跳到首项 / 末项；
 * - 负数或越界的当前索引：按下方向从头部开始、按上方向从尾部开始，
 *   与“打开下拉时未选中任何项”的场景一致；
 * - 空列表：任何键都返回 -1。
 *
 * @param key 触发的按键（"ArrowDown" | "ArrowUp" | "Home" | "End"）
 * @param current 当前高亮索引（可为 -1 表示无高亮）
 * @param count 列表项总数
 * @returns 新的高亮索引；count <= 0 时恒为 -1
 */
export function stepHighlightIndex(
  key: "ArrowDown" | "ArrowUp" | "Home" | "End",
  current: number,
  count: number
): number {
  if (count <= 0) return -1;
  const cur = current >= 0 && current < count ? current : -1;
  switch (key) {
    case "ArrowDown":
      return cur < 0 ? 0 : (cur + 1) % count;
    case "ArrowUp":
      return cur < 0 ? count - 1 : (cur - 1 + count) % count;
    case "Home":
      return 0;
    case "End":
      return count - 1;
  }
}