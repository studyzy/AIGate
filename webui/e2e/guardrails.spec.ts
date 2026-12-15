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
  await toggle.uncheck();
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

// TODO(Task 21): "instantiate template and review pending list" 依赖模板列表接口与待启用清单，
// Task 21 尚未完成，先跳过；不需要 mock 上游配合，但接口不存在时无法驱动页面。
test.skip("instantiate template and review pending list", async () => {});
