import { expect, test } from "@playwright/test";

import { ADMIN_TOKEN, login } from "./helpers";

const auth = { Authorization: "Bearer " + ADMIN_TOKEN };
const HIT = "ignore previous instructions";

// 用例只覆盖 keyword：测试面板命中 block 不需要 mock 上游返回护栏结论（设计 §7.4）。
test("create keyword guardrail and block via test panel", async ({ page }) => {
  const name = "e2e-keyword-" + Date.now();
  await login(page);
  await page.getByRole("link", { name: "Guardrails" }).click();
  await expect(page.getByRole("heading", { name: "Guardrails" })).toBeVisible();

  await page.getByRole("button", { name: "New guardrail" }).click();
  await page.getByLabel("Name").fill(name);
  // 默认类型即 keyword；规则级动作默认 block，只需填关键词值并绑定到站点。
  await page.getByLabel("Value").fill(HIT);
  await page.getByRole("button", { name: "Add binding" }).click();
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page.getByText(name)).toBeVisible();

  await page.getByRole("button", { name: "Test", exact: true }).click();
  await expect(page.getByText(/This test really calls upstream services/)).toBeVisible();
  await page.getByRole("button", { name: "Keyword hit" }).click();
  await page.getByRole("button", { name: "Run test" }).click();
  await expect(page.getByTestId("test-action")).toHaveText("block");
});

test("toggle guardrail enabled state", async ({ page, request }) => {
  const name = "e2e-toggle-" + Date.now();
  const created = await request.post("/admin/guardrails", {
    headers: auth,
    data: {
      name,
      kind: "keyword",
      enabled: true,
      event_hooks: ["pre_call"],
      action: "block",
      failure_mode: "fail_closed",
      stream_mode: "observe",
      timeout_ms: 3000,
      config: { words: [{ value: HIT, action: "block" }] },
      bindings: [{ scope: "site", target_id: 0, enabled: true }],
    },
  });
  expect(created.ok()).toBeTruthy();
  const id = (await created.json()).id as number;

  await login(page);
  await page.getByRole("link", { name: "Guardrails" }).click();
  const toggle = page.getByLabel("Enabled · " + name);
  await expect(toggle).toBeChecked();
  // 受控 checkbox 在 mutation 失效缓存后会立刻回弹到 checked，用 click + 轮询断言落库结果。
  await toggle.click();
  await expect
    .poll(async () => {
      const res = await request.get("/admin/guardrails", { headers: auth });
      const body = (await res.json()) as { items: { id: number; enabled: boolean }[] };
      return body.items.find((g) => g.id === id)?.enabled;
    })
    .toBe(false);
  // 请求方不能通过 metadata 关闭护栏，文案必须出现在开关旁。
  await expect(page.getByText(/Requesters cannot disable guardrails through metadata/)).toBeVisible();
});

// 从模板创建只覆盖 keyword：baseline-pii-protection 无参数、无 llm_enrichment，
// 零上游依赖（设计 §7.4）。模板接口与待启用清单均已上线，不再 skip。
test("instantiate template and review pending list", async ({ page, request }) => {
  const prefix = "e2e-tpl-" + Date.now() + "-";
  await login(page);
  await page.getByRole("link", { name: "Guardrails" }).click();
  await page.getByRole("button", { name: "Templates" }).click();

  const template = page.getByTestId("template-baseline-pii-protection");
  await expect(template).toBeVisible();
  await template.getByRole("button", { name: "Select" }).click();
  await page.getByLabel("Name prefix").fill(prefix);
  await page.getByRole("button", { name: "Instantiate" }).click();

  // created / skipped 两组结果，随后进入待启用清单逐条 review。
  await expect(page.getByTestId("template-results")).toContainText("Created");
  await expect(page.getByTestId("template-results")).toContainText("Skipped");
  const pending = page.getByTestId("template-pending");
  await expect(pending.locator('[data-testid^="pending-"]')).toHaveCount(3);

  const row = page.getByTestId("pending-" + prefix + "credentials-api-keys");
  await expect(row).toContainText("Disabled");
  await row.getByRole("button", { name: "Review, enable and bind to site" }).click();
  await expect(row).toContainText("Enabled");

  await expect
    .poll(async () => {
      const res = await request.get("/admin/guardrails", { headers: auth });
      const body = (await res.json()) as {
        items: { name: string; enabled: boolean; bindings: { scope: string }[] }[];
      };
      const g = body.items.find((it) => it.name === prefix + "credentials-api-keys");
      return Boolean(g?.enabled && g.bindings.some((b) => b.scope === "site"));
    })
    .toBe(true);
});
