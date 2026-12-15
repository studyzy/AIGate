import { useState } from "react";

import { useCredentials, type GuardrailConfig } from "@/api/guardrails";
import { Button, Field, Input, Select } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";

// http 的 config 对齐 internal/guardrail/httpguard/httpguard.go：
// 顶层 action 不展示，动作由远端响应映射；密钥只引用 credentials，不出现明文。
// 管理面详情里的 header_secrets 值是掩码后的凭据键名，绝不能原样写回。
interface SecretRow {
  header: string;
  key: string;
}

export function HTTPConfig({
  config,
  maskedHeaderSecrets = {},
  onChange,
  onHeaderSecretsChange,
}: {
  config: GuardrailConfig;
  maskedHeaderSecrets?: Record<string, string>;
  onChange: (next: GuardrailConfig) => void;
  onHeaderSecretsChange?: (secrets: Record<string, string>, incomplete: boolean) => void;
}) {
  const { t } = useI18n();
  const credentials = useCredentials();
  const [rows, setRows] = useState<SecretRow[]>(() =>
    Object.keys(maskedHeaderSecrets).map((header) => ({ header, key: "" })),
  );

  const secretKeys = Array.from(
    new Set(
      (credentials.data?.credentials ?? []).flatMap((credential) =>
        (credential.secrets ?? []).map((secret) => secret.key),
      ),
    ),
  ).sort();

  // 普通字段编辑时剥掉 header_secrets：掩码留在 state 里也不该随整串 config 写回。
  function change(patch: Partial<GuardrailConfig>) {
    const rest: GuardrailConfig = { ...config };
    delete rest.header_secrets;
    onChange({ ...rest, ...patch });
  }

  function emitSecrets(next: SecretRow[]) {
    setRows(next);
    const secrets: Record<string, string> = {};
    let incomplete = false;
    next.forEach((row) => {
      if (!row.header.trim() || !row.key) {
        incomplete = true;
        return;
      }
      secrets[row.header.trim()] = row.key;
    });
    onHeaderSecretsChange?.(secrets, incomplete);
  }

  return (
    <div className="space-y-3">
      <p className="rounded-md bg-slate-50 p-2 text-xs text-slate-600">{t("guardrail.actionHttpHint")}</p>
      <Field label={t("http.url")} hint={t("http.urlHint")}>
        <Input
          value={String(config.url ?? "")}
          aria-label={t("http.url")}
          onChange={(e) => change({ url: e.target.value })}
        />
      </Field>
      <div className="grid grid-cols-2 gap-2">
        <Field label={t("http.credential")}>
          <Select
            value={String(config.credential_id ?? 0)}
            onChange={(e) => change({ credential_id: Number(e.target.value) })}
          >
            <option value="0">{t("http.credentialNone")}</option>
            {(credentials.data?.credentials ?? []).map((credential) => (
              <option key={credential.id} value={credential.id}>
                {credential.name} (#{credential.id})
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t("http.maxConcurrency")}>
          <Input
            type="number"
            value={String(config.max_concurrency ?? 0)}
            onChange={(e) => change({ max_concurrency: Number(e.target.value) })}
          />
        </Field>
      </div>
      <Field label={t("http.timeout")} hint={"10s"}>
        <Input value={String(config.timeout ?? "")} onChange={(e) => change({ timeout: e.target.value })} />
      </Field>

      <div>
        <div className="mb-1 text-sm font-medium text-slate-700">{t("http.headerSecrets")}</div>
        {rows.map((row, index) => (
          <div key={index} className="mb-2 rounded-md border border-slate-200 p-2">
            <div className="grid grid-cols-2 gap-2">
              <Field label={t("http.headerName")}>
                <Input
                  value={row.header}
                  onChange={(e) =>
                    emitSecrets(rows.map((item, i) => (i === index ? { ...item, header: e.target.value } : item)))
                  }
                />
              </Field>
              <Field label={t("http.secretKey")}>
                <Select
                  value={row.key}
                  data-testid={"http-secret-key-" + index}
                  onChange={(e) =>
                    emitSecrets(rows.map((item, i) => (i === index ? { ...item, key: e.target.value } : item)))
                  }
                >
                  <option value="">{t("http.secretKeyMasked")}</option>
                  {secretKeys.map((key) => (
                    <option key={key} value={key}>
                      {key}
                    </option>
                  ))}
                </Select>
              </Field>
            </div>
            <Button
              variant="ghost"
              className="mt-1 text-red-600"
              onClick={() => emitSecrets(rows.filter((_, i) => i !== index))}
            >
              {t("guardrail.binding.remove")}
            </Button>
          </div>
        ))}
        <Button variant="secondary" onClick={() => emitSecrets([...rows, { header: "", key: "" }])}>
          {t("http.addHeaderSecret")}
        </Button>
        <p className="mt-1 text-xs text-slate-500">{t("http.headerSecretsHint")}</p>
      </div>
    </div>
  );
}
