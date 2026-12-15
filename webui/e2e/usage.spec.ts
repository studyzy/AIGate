import { expect, test } from "@playwright/test";

import { ADMIN_TOKEN, login, seed } from "./helpers";

const HEADERS = { Authorization: "Bearer " + ADMIN_TOKEN };

test("records a proxied request in the usage page", async ({ page, request }) => {
  const suffix = String(Date.now());
  const { token, modelKey, modelName, serviceModelID, modelID, upstreamModelKey } = await seed(request, suffix);

  const chat = await request.post("/v1/chat/completions", {
    headers: { Authorization: "Bearer " + token },
    data: { model: modelKey, messages: [{ role: "user", content: "ping" }] },
  });
  expect(chat.ok()).toBeTruthy();

  // 用量同时记上下游两个维度：上游 ID 用于计价，下游 ID 是请求命中的对外名。
  await expect
    .poll(async () => {
      const res = await request.get(
        "/admin/usage/logs?start=2020-01-01&end=2999-01-01&page=1&page_size=50",
        { headers: HEADERS },
      );
      if (!res.ok()) return null;
      const rows = ((await res.json()) as {
        logs: { provider_model_id: number; service_model_id: number; model: string }[];
      }).logs;
      return rows.find((r) => r.model === upstreamModelKey) ?? null;
    })
    .toMatchObject({ provider_model_id: modelID, service_model_id: serviceModelID });

  await login(page);
  await page.getByRole("link", { name: "Usage" }).click();
  await page.getByLabel("Group by").selectOption("model");
  await expect(page.getByRole("table")).toBeVisible();
  // 聚合行按下游对外名展示（用户视角），回退到上游展示名。
  await expect(page.getByText(modelName).first()).toBeVisible();

  // 明细表的两列金额：模型币种金额与结算币种金额。
  await page.getByRole("button", { name: "Request logs" }).click();
  await expect(page.getByRole("columnheader", { name: "Cost (model currency)" })).toBeVisible();
  await expect(page.getByRole("columnheader", { name: "Cost (settlement)" })).toBeVisible();
});

test("shows cost columns and total in the usage report", async ({ page }) => {
  await login(page);
  await page.goto("/ui/usage");
  await expect(page.getByRole("columnheader", { name: "Cost (settlement)" })).toBeVisible();
  await expect(page.getByTestId("usage-total-cost")).toContainText("¥");
});