import { describe, expect, it } from "vitest";
import { detailHasAIServices, resolveEffectiveNodeTab, resolveNodeAIPresence } from "./aiPresence";

describe("aiPresence", () => {
  it("detects AI services from services, manual endpoints, or GPU processes", () => {
    expect(detailHasAIServices({ services: [], manual_endpoints: [], gpu_processes: [] })).toBe(false);
    expect(detailHasAIServices({ services: [{} as never], manual_endpoints: [] })).toBe(true);
    expect(detailHasAIServices({ services: [], manual_endpoints: [{} as never] })).toBe(true);
    expect(detailHasAIServices({ services: [], manual_endpoints: [], gpu_processes: [{} as never] })).toBe(true);
  });

  it("prefers fresh per-node override over topology snapshot", () => {
    expect(resolveNodeAIPresence({ has_ai_services: false, ai_service_count: 0 })).toEqual({
      hasAI: false,
      serviceCount: 0,
    });
    expect(
      resolveNodeAIPresence(
        { has_ai_services: false, ai_service_count: 0 },
        { hasAI: true, serviceCount: 2 }
      )
    ).toEqual({
      hasAI: true,
      serviceCount: 2,
    });
  });

  it("falls back ai tab to topology only once AI absence is known", () => {
    expect(
      resolveEffectiveNodeTab({
        activeTab: "ai",
        role: "admin",
        hasAIServices: false,
        aiKnown: false,
      })
    ).toBe("ai");

    expect(
      resolveEffectiveNodeTab({
        activeTab: "ai",
        role: "admin",
        hasAIServices: false,
        aiKnown: true,
      })
    ).toBe("topology");

    expect(
      resolveEffectiveNodeTab({
        activeTab: "ai",
        role: "viewer",
        hasAIServices: true,
        aiKnown: true,
      })
    ).toBe("ai");

    expect(
      resolveEffectiveNodeTab({
        activeTab: "terminal",
        role: "operator",
        hasAIServices: true,
        aiKnown: true,
      })
    ).toBe("topology");
  });
});
