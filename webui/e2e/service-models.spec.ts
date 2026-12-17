import { expect, test } from "@playwright/test";

import { ADMIN_TOKEN, createCredential, createDecisionModel, createServiceModel, login, providerModelID, seed } from "./helpers";

// 模型服务页的用户路径：建下游名（策略表单由 StrategyDescriptor 渲染）
// → 加候选上游边 → 预览路由结果。上游/凭据由 seed 造好。

const HEADERS = { Authorization: "Bearer " + ADMIN_TOKEN };

test("creates a model service from the strategy form, adds a target and previews it", async ({ page, request }) => {
  const suffix = String(Date.now());
  await seed(request, suffix);
  const upstreamID = await providerModelID(request, "mock-model-" + suffix);
  // 决策模型字段只列决策协议行：普通 chat 上游选不中，另建一行决策协议上游。
  const decisionModelID = await createDecisionModel(request, {
    modelKey: "mock-decider-" + suffix,
    credentialID: await createCredential(request, "cred-decider-" + suffix),
  });
  const serviceName = "svc-ui-" + suffix;

  await login(page);
  await page.getByRole("link", { name: "Model services" }).click();
  await expect(page.getByRole("heading", { name: "Model services" })).toBeVisible();

  await page.getByRole("button", { name: "New model service" }).click();
  const dialog = page.getByRole("dialog", { name: "New model service" });

  // 策略下拉来自 GET /admin/service-models/strategies，字段由 Describe() 下发。
  const strategy = dialog.getByTestId("service-model-strategy");
  await expect(strategy.locator("option")).not.toHaveCount(0);
  // 策略目录按名字排序（cost-based 在首位），但新建默认仍是 simple-shuffle。
  await expect(strategy).toHaveValue("simple-shuffle");
  // 本用例验证 decision 表单的字段渲染与落库，显式切换过去。
  await strategy.selectOption("decision");
  await expect(strategy).toHaveValue("decision");

  await dialog.getByTestId("service-model-name").fill(serviceName);
  await dialog.getByTestId("service-model-display-name").fill("UI " + suffix);
  await dialog.getByTestId("service-model-context-window").fill("128000");
  await dialog.getByTestId("service-model-max-output-tokens").fill("8192");
  await dialog.getByTestId("service-model-supports-image").check();
  await dialog.getByTestId("service-model-effort-levels").getByRole("checkbox", { name: "high", exact: true }).check();
  // decision 策略的必需字段：决策模型下拉，只列决策协议的上游行。
  const decisionSelect = dialog.getByTestId("strategy-field-decision_model_id");
  await expect(decisionSelect).toBeVisible();
  await decisionSelect.selectOption(String(decisionModelID));
  await dialog.getByTestId("strategy-field-max_candidates").fill("3");
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog).toHaveCount(0);

  // 落库形状：name_key 由 name 归一化派生，策略配置被规范化（默认值补齐）。
  const created = await request.get("/admin/service-models", { headers: HEADERS });
  const list = (await created.json()).service_models as {
    id: number;
    name: string;
    name_key: string;
    routing_strategy: string;
    routing_strategy_args: string;
    context_window: number;
    supports_image: boolean;
    effort_levels: string[];
  }[];
  const svc = list.find((m) => m.name === serviceName);
  expect(svc).toBeTruthy();
  expect(svc!.name_key).toBe(serviceName.toLowerCase());
  expect(svc!.routing_strategy).toBe("decision");
  expect(JSON.parse(svc!.routing_strategy_args)).toMatchObject({
    decision_model_id: decisionModelID,
    max_candidates: 3,
  });
  expect(svc!.context_window).toBe(128000);
  expect(svc!.supports_image).toBe(true);
  expect(svc!.effort_levels).toEqual(["high"]);

  // 候选上游边：列表里编辑作用域/优先级，保存后落库。
  const row = page.getByRole("row").filter({ hasText: serviceName }).first();
  await row.getByRole("button", { name: "Routing settings" }).click();
  const targets = page.getByRole("dialog", { name: /Routing settings/ });
  await expect(targets.getByText("No candidate upstreams yet")).toBeVisible();

  await targets.getByTestId("new-target-provider").selectOption(String(upstreamID));
  await targets.getByTestId("new-target-scope").selectOption("key");
  await targets.getByTestId("new-target-scope-id").fill("7");
  await targets.getByTestId("new-target-priority").fill("5");
  await targets.getByTestId("new-target-add").click();

  const enabled = targets.getByTestId(/^target-enabled-/).first();
  await expect(enabled).toBeVisible();
  await expect(enabled).toBeChecked();
  const scopeSelect = targets.getByTestId(/^target-scope-/).first();
  await expect(scopeSelect).toHaveValue("key");
  // 抽屉的 × 与底部按钮都叫 Close，用 Escape 关闭避免 strict mode 冲突。
  await page.keyboard.press("Escape");
  await expect(targets).toHaveCount(0);

  const targetsResp = await request.get("/admin/service-models/" + svc!.id + "/targets", { headers: HEADERS });
  const rows = (await targetsResp.json()).targets as {
    provider_model_id: number;
    scope: string;
    scope_id: number;
    priority: number;
  }[];
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ provider_model_id: upstreamID, scope: "key", scope_id: 7, priority: 5 });

  // 预览：用真实密钥跑一次策略判断。seed 造的密钥绑定了另一个下游名，
  // 这里用独立的下游名 + 同一条 global 候选边，候选唯一故走 single_candidate。
  const keys = await request.get("/admin/keys", { headers: HEADERS });
  const keyID = ((await keys.json()).keys as { id: number }[])[0].id;
  await request.post("/admin/service-models/" + svc!.id + "/targets", {
    headers: HEADERS,
    data: { provider_model_id: upstreamID, scope: "global", priority: 0, enabled: true },
  });

  await row.getByRole("button", { name: "Preview" }).click();
  const preview = page.getByRole("dialog", { name: "Preview routing" });
  await preview.getByTestId("preview-key").fill(String(keyID));
  await preview.getByTestId("preview-message").fill("hello");
  await preview.getByRole("button", { name: "Run preview" }).click();

  const result = preview.getByTestId("service-model-preview-result");
  await expect(result).toBeVisible();
  await expect(result).toContainText("Decision model routing");
  await expect(result).toContainText("#" + upstreamID);
});

test("deletes a model service and its edges", async ({ page, request }) => {
  const suffix = "del-" + String(Date.now());
  await seed(request, suffix);
  const upstreamID = await providerModelID(request, "mock-model-" + suffix);
  const serviceName = await createServiceModel(request, {
    name: "svc-del-" + suffix,
    providerModelID: upstreamID,
  });
  expect(serviceName).toBeGreaterThan(0);

  await login(page);
  await page.getByRole("link", { name: "Model services" }).click();
  const row = page.getByRole("row").filter({ hasText: "svc-del-" + suffix }).first();
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: "Delete" }).click();
  const confirm = page.getByRole("alertdialog");
  await expect(confirm).toBeVisible();
  await confirm.getByRole("button", { name: "Confirm" }).click();
  await expect(row).toHaveCount(0);

  const gone = await request.get("/admin/service-models/" + serviceName, { headers: HEADERS });
  expect(gone.status()).toBe(404);
});
// 回归：global 边的 scope_id 恒为 0，而 PUT 会把请求里缺省的字段与库里旧值合并后
// 再规范化。只发 { scope: "key" } 会被旧 scope_id=0 判成非法（scope=key 缺 scope id），
// 修前的唯一出路是删边重建。这里钉住「能收窄到 key 也能收回 global」。
test("narrows a global edge to key scope and back", async ({ page, request }) => {
  const suffix = "narrow-" + String(Date.now());
  await seed(request, suffix);
  const upstreamID = await providerModelID(request, "mock-model-" + suffix);
  const serviceModelID = await createServiceModel(request, {
    name: "svc-narrow-" + suffix,
    providerModelID: upstreamID,
  });

  await login(page);
  await page.getByRole("link", { name: "Model services" }).click();
  const row = page.getByRole("row").filter({ hasText: "svc-narrow-" + suffix }).first();
  await row.getByRole("button", { name: "Routing settings" }).click();
  const targets = page.getByRole("dialog", { name: /Routing settings/ });

  const scope = targets.getByTestId(/^target-scope-/).first();
  const scopeID = targets.getByTestId(/^target-scope-id-/).first();
  await expect(scope).toHaveValue("global");
  await expect(scopeID).toHaveValue("");

  // 没有 ID 时「更具体」的作用域不可选（global 永远可选，否则清空 ID 就回不去）。
  await expect(scope.locator('option[value="key"]')).toBeDisabled();

  // 先填 ID（此时只改草稿、不发请求），再切作用域 → 一次成对的 PUT。
  await scopeID.fill("42");
  await expect(scope.locator('option[value="key"]')).toBeEnabled();
  await scope.selectOption("key");
  await expect(scope).toHaveValue("key");

  const current = async () => {
    const res = await request.get("/admin/service-models/" + serviceModelID + "/targets", { headers: HEADERS });
    const rows = ((await res.json()) as { targets: { scope: string; scope_id: number }[] }).targets;
    return rows[0] ?? null;
  };
  await expect.poll(current).toMatchObject({ scope: "key", scope_id: 42 });

  // 收回 global：global 恒用 0，不读输入框里残留的 ID。
  await scope.selectOption("global");
  await expect.poll(current).toMatchObject({ scope: "global", scope_id: 0 });
});
