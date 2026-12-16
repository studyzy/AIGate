import { describe, expect, it } from "vitest";

import { en } from "./en";
import { translate } from "./index";
import { zhCN } from "./zh-CN";

describe("i18n", () => {
  it("keeps english and chinese key sets identical", () => {
    expect(Object.keys(zhCN).sort()).toEqual(Object.keys(en).sort());
  });

  it("exposes rate-limit labels in both languages", () => {
    for (const key of ["key.rpm", "key.tpm", "key.modelRateLimits", "key.addModelLimit",
                       "key.selectModel", "model.rpm", "model.tpm", "model.rpmHint"]) {
      expect(en[key as keyof typeof en]).toBeTruthy();
      expect(zhCN[key as keyof typeof zhCN]).toBeTruthy();
    }
  });

  it("translates by language", () => {
    expect(translate("en", "nav.dashboard")).toBe("Overview");
    expect(translate("zh-CN", "nav.dashboard")).toBe("总览");
  });

  it("interpolates named placeholders", () => {
    expect(translate("en", "app.name", { name: "x" })).toBe("AIGate Console");
  });
});
