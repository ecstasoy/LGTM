import { describe, expect, it } from "vitest";

import { compareRisks, type Risk } from "./types";

// Severity is typed as a union, but cached reviews and older backends can still deliver other strings.
function risk(severity: string, confidence = 0.5): Risk {
  return { file: "a.go", severity: severity as Risk["severity"], category: "bug", confidence, reason: "" };
}

const order = (risks: Risk[]) => [...risks].sort(compareRisks).map((r) => `${r.severity}:${r.confidence}`);

describe("compareRisks", () => {
  it("orders by severity, high first", () => {
    expect(order([risk("low"), risk("high"), risk("medium")])).toEqual(["high:0.5", "medium:0.5", "low:0.5"]);
  });

  it("breaks severity ties by confidence, high first", () => {
    expect(order([risk("high", 0.6), risk("high", 0.9)])).toEqual(["high:0.9", "high:0.6"]);
  });

  it("sorts an unknown severity after low", () => {
    expect(order([risk("critical", 0.99), risk("low", 0.1), risk("high", 0.2)])).toEqual([
      "high:0.2",
      "low:0.1",
      "critical:0.99",
    ]);
  });

  it("does not treat Object.prototype keys as known severities", () => {
    expect(order([risk("constructor"), risk("toString"), risk("low")])[0]).toBe("low:0.5");
  });
});
