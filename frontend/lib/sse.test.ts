import { expect, it } from "vitest";

import { steerTooLong } from "./sse";

it("counts follow-up code points after trimming the submitted text", () => {
  expect(steerTooLong("  " + "😀".repeat(2000) + "  ")).toBe(false);
  expect(steerTooLong("问".repeat(2001))).toBe(true);
  expect(steerTooLong("😀".repeat(2001))).toBe(true);
});
