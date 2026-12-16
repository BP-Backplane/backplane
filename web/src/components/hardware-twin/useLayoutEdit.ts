import { useEffect, useRef, useState } from "react";
import { toast } from "sonner";
import type { NodeLayoutOverride } from "../../types/backplane";

interface UseLayoutEditArgs {
  nodeId: string;
  topoLayout?: Record<string, NodeLayoutOverride>;
  onSavedLayout: (layout: Record<string, NodeLayoutOverride>) => void;
}

interface NodeDragState {
  id: string;
  startX: number;
  startY: number;
  origX: number;
  origY: number;
  prevSnapshot: Record<string, NodeLayoutOverride>;
}

/**
 * 拓扑编辑模式状态：草稿布局、撤销栈、节点拖动与保存。
 * 非编辑模式下跟随服务端 topo.layout 同步；切换节点时整体重置。
 */
export function useLayoutEdit({ nodeId, topoLayout, onSavedLayout }: UseLayoutEditArgs) {
  const [editMode, setEditMode] = useState(false);
  const [draftOverrides, setDraftOverrides] = useState<Record<string, NodeLayoutOverride>>(
    () => topoLayout ?? {}
  );
  const [undoStack, setUndoStack] = useState<Array<Record<string, NodeLayoutOverride>>>([]);
  const [saving, setSaving] = useState(false);
  const editModeRef = useRef(editMode);
  editModeRef.current = editMode;

  useEffect(() => {
    if (editModeRef.current) return;
    setDraftOverrides(topoLayout ?? {});
    setUndoStack([]);
  }, [nodeId, topoLayout]);

  useEffect(() => {
    setEditMode(false);
    setDraftOverrides(topoLayout ?? {});
    setUndoStack([]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nodeId]);

  // Dragging state in Edit Mode
  const dragRef = useRef<NodeDragState | null>(null);
  const justDraggedRef = useRef(false);

  const cancelEdit = () => {
    setEditMode(false);
    setDraftOverrides(topoLayout ?? {});
    setUndoStack([]);
  };

  const undoLastMove = () => {
    setUndoStack((prev) => {
      if (prev.length === 0) return prev;
      const last = prev[prev.length - 1];
      setDraftOverrides(last);
      return prev.slice(0, -1);
    });
  };

  const handlePointerDown = (
    e: React.PointerEvent,
    item: { node: { id: string }; x: number; y: number }
  ) => {
    if (!editMode) {
      return;
    }
    e.stopPropagation();
    (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId);
    justDraggedRef.current = false;
    dragRef.current = {
      id: item.node.id,
      startX: e.clientX,
      startY: e.clientY,
      origX: item.x,
      origY: item.y,
      prevSnapshot: { ...draftOverrides },
    };
  };

  const handlePointerMove = (e: React.PointerEvent) => {
    const drag = dragRef.current;
    if (!drag || !editMode) return;
    const dx = e.clientX - drag.startX;
    const dy = e.clientY - drag.startY;
    if (Math.hypot(dx, dy) > 3) {
      justDraggedRef.current = true;
    }
    setDraftOverrides((prev) => ({
      ...prev,
      [drag.id]: {
        ...prev[drag.id],
        x: Math.max(8, Math.round(drag.origX + dx)),
        y: Math.max(8, Math.round(drag.origY + dy)),
      },
    }));
  };

  const handlePointerUp = () => {
    const drag = dragRef.current;
    dragRef.current = null;
    if (editMode && drag && justDraggedRef.current) {
      setUndoStack((prev) => [...prev, drag.prevSnapshot]);
    }
    if (justDraggedRef.current) {
      setTimeout(() => {
        justDraggedRef.current = false;
      }, 0);
    }
  };

  const saveLayout = async () => {
    setSaving(true);
    try {
      const resp = await fetch(`/api/v1/nodes/${nodeId}/topology/layout`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(draftOverrides),
      });
      if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
      onSavedLayout(draftOverrides);
      toast.success("拓扑布局与丝印标注已保存");
      setEditMode(false);
    } catch (err) {
      toast.error(`保存失败: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  return {
    editMode,
    setEditMode,
    draftOverrides,
    setDraftOverrides,
    undoStack,
    setUndoStack,
    saving,
    justDraggedRef,
    cancelEdit,
    undoLastMove,
    handlePointerDown,
    handlePointerMove,
    handlePointerUp,
    saveLayout,
  };
}