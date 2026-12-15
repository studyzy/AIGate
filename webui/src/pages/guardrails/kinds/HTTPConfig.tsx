import { useCredentials, type GuardrailConfig } from "@/api/guardrails";
import { Field, Input, Select } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";

// http 的 config 对齐 internal/guardrail/httpguard/httpguard.go：
// 顶层 action 不展示，动作由远端响应映射；密钥只引用 credentials，不出现明文。
export function HTTPConfig({
  config,
  onChange,
}: {
  config: GuardrailConfig;
  onChange: (next: GuardrailConfig) => void;
}) {
  const { t } = useI18n();
  const credentials = useCredentials();

  return (
    <div className="space-y-3">
      <p className="rounded-md bg-slate-50 p-2 text-xs text-slate-600">{t("guardrail.actionHttpHint")}</p>
      <Field label={t("http.url")} hint={t("http.urlHint")}>
        <Input value={String(config.url ?? "")} onChange={(e) => onChange({ ...config, url: e.target.value })} />
      </Field>
      <div className="grid grid-cols-2 gap-2">
        <Field label={t("http.credential")}>
          <Select
            value={String(config.credential_id ?? 0)}
            onChange={(e) => onChange({ ...config, credential_id: Number(e.target.value) })}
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
            onChange={(e) => onChange({ ...config, max_concurrency: Number(e.target.value) })}
          />
        </Field>
      </div>
      <Field label={t("http.timeout")} hint={"10s"}>
        <Input value={String(config.timeout ?? "")} onChange={(e) => onChange({ ...config, timeout: e.target.value })} />
      </Field>
    </div>
  );
}
