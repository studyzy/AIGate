import { expect, test } from "@playwright/test";

import { createCredential, createCredentialInDialog, createDecisionModel, login, providerModelID } from "./helpers";

test("guides an empty install to a working key", async ({ page, request }) => {
  await login(page);

  // 供应商 = 凭据 + 上游地址 + 模型列表；凭据在同一个表单里内联创建。
  await page.getByRole("link", { name: "Providers" }).click();
  // 不假定库是空的：同一轮里其他 spec 可能已经建过供应商，这里只等页面就绪。
  // 供应商页空态与页头各有一个 New provider，strict mode 下要点第一个。
  await expect(page.getByRole("button", { name: "New provider" }).first()).toBeVisible();
  await page.getByRole("button", { name: "New provider" }).first().click();
  await page.getByLabel("Provider", { exact: true }).fill("openai");
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await createCredentialInDialog(page, "e2e-cred");
  await page.getByRole("button", { name: "Fetch models" }).click();
  await expect(page.getByRole("checkbox", { name: "mock-model-e2e" })).toBeChecked();
  await expect(page.getByRole("checkbox", { name: "mock-model-fallback" })).toBeChecked();
  await page.getByRole("checkbox", { name: "mock-model-rich" }).uncheck();
  await page.getByRole("button", { name: "Save" }).click();

  const providerRow = page.getByTestId("provider-row-openai");
  await expect(providerRow).toBeVisible();
  await providerRow.getByText("openai", { exact: true }).click();
  const modelRow = page.getByTestId("model-row-mock-model-e2e");
  await expect(modelRow).toBeVisible();
  await modelRow.getByRole("button", { name: "Expand" }).click();
  await page.getByRole("button", { name: "Test connectivity" }).first().click();
  // 探测是真实对话请求：toast 里必须出现上游回复内容，而不是只报「连通」。
  await expect(page.getByText(/upstream replied: hello/i).first()).toBeVisible();

  // 上游模型不能直接被密钥绑定：先建下游对外名，再把候选上游连上来。
  // 决策模型是站点级上游直连，所以要一个真实的上游 ID 才能过 ValidateConfig；
  // 决策模型下拉只列决策协议行，故另建一行 openai-decisions 上游。
  const upstreamID = await providerModelID(request, "mock-model-e2e");
  const decisionModelID = await createDecisionModel(request, {
    modelKey: "mock-decider-e2e",
    credentialID: await createCredential(request, "e2e-decision-cred"),
  });

  await page.getByRole("link", { name: "Model services" }).click();
  await expect(page.getByRole("heading", { name: "Model services" })).toBeVisible();
  await page.getByRole("button", { name: "New model service" }).click();
  const serviceDialog = page.getByRole("dialog", { name: "New model service" });
  await serviceDialog.getByTestId("service-model-name").fill("e2e-chat");
  await serviceDialog.getByTestId("service-model-display-name").fill("E2E chat");
  // 新建默认策略是 simple-shuffle；这个用例要走 decision 的决策模型字段。
  await serviceDialog.getByTestId("service-model-strategy").selectOption("decision");
  await serviceDialog.getByTestId("strategy-field-decision_model_id").selectOption(String(decisionModelID));
  await serviceDialog.getByRole("button", { name: "Save" }).click();
  await expect(serviceDialog).toHaveCount(0);

  // 新下游名出现在列表里，匹配键是归一化后的名字。
  const serviceRow = page.getByRole("row").filter({ hasText: "e2e-chat" }).first();
  await expect(serviceRow).toBeVisible();

  // 候选上游：一条 global 边，让这个对外名有实际可达的上游。
  await serviceRow.getByRole("button", { name: "Routing settings" }).click();
  const targetsDialog = page.getByRole("dialog", { name: /Routing settings/ });
  await targetsDialog.getByTestId("new-target-provider").selectOption(String(upstreamID));
  await targetsDialog.getByTestId("new-target-add").click();
  await expect(targetsDialog.getByTestId(/^target-enabled-/).first()).toBeVisible();
  // 抽屉的 × 与底部按钮都叫 Close，用 Escape 关闭避免 strict mode 冲突。
  await page.keyboard.press("Escape");
  await expect(targetsDialog).toHaveCount(0);

  await page.getByRole("link", { name: "Users" }).click();
  await page.getByRole("button", { name: "New user" }).click();
  await page.getByLabel("Username").fill("e2e-user");
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByTestId("token-value")).toBeVisible();
  await page.getByRole("button", { name: "Close" }).click();

  // 密钥只绑定下游名（可见性）：没有 primary/fallback 角色，也没有绑定级密钥。
  await page.getByRole("link", { name: "Keys" }).click();
  // 密钥页页头与空态各有一个 New key，同样取第一个。
  await page.getByRole("button", { name: "New key" }).first().click();
  await page.getByLabel("Name").fill("e2e-key");
  await page.getByLabel("User").selectOption({ label: "e2e-user" });
  await page.getByRole("button", { name: "Add binding" }).click();
  await page.getByTestId("binding-model-0").selectOption({ label: "e2e-chat" });
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByTestId("token-value")).toBeVisible();
  await expect(page.getByTestId("token-value")).toHaveText(/^sk-/);

  // 端到端：用这个密钥按对外名发一次请求，应该真的走通。
  const key = page.getByTestId("token-value");
  const token = (await key.textContent()) ?? "";
  const chat = await request.post("/v1/chat/completions", {
    headers: { Authorization: "Bearer " + token.trim() },
    data: { model: "e2e-chat", messages: [{ role: "user", content: "ping" }] },
  });
  expect(chat.ok()).toBeTruthy();
  // 响应体回显下游对外名，响应头仍是上游 model_id（裁决 24/38）。
  expect((await chat.json()).model).toBe("e2e-chat");
  expect(chat.headers()["x-aigate-routed-model"]).toBe("mock-model-e2e");
});
