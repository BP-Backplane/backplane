// HardwareTwin3D 的 THREE.Object3D 纹理收集与资源释放辅助（纯函数）。

import * as THREE from "three";

export function collectObjectTextures(root: THREE.Object3D, out: Set<THREE.Texture>) {
  root.traverse((obj) => {
    const mat = (obj as THREE.Mesh).material;
    const mats = Array.isArray(mat) ? mat : mat ? [mat] : [];
    for (const m of mats) {
      for (const val of Object.values(m)) {
        if (val && typeof val === "object" && (val as THREE.Texture).isTexture) {
          out.add(val as THREE.Texture);
        }
      }
    }
  });
}

export function disposeObject3D(root: THREE.Object3D) {
  root.traverse((obj) => {
    const mesh = obj as THREE.Mesh;
    if (mesh.geometry) {
      mesh.geometry.dispose();
    }
    const mat = mesh.material;
    if (Array.isArray(mat)) {
      mat.forEach((m) => m.dispose());
    } else if (mat) {
      mat.dispose();
    }
  });
}
