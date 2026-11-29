const RESPONSE_CACHE_CONFIG_GENERATION = "response_cache_config_generation";
const OUTPUT_GUARD_CONFIG_GENERATION = "output_guard_config_generation";
const CODEX_IMAGES_DEFAULT_MAIN_MODEL = "codex_images_default_main_model";
// 后端按当前 Resin 配置现算的只读摘要,回写没有意义。
const CODEX_EGRESS = "codex_egress";
const CODEX_CLIENT_VERSIONS = "codex_client_versions";
// This account-level choice is written only by its explicit autosave switch.
const IMPORT_TRAINING_OPT_OUT = "import_training_opt_out_enabled";

export function buildWritableSettingsPayload<
  T extends object,
>(settings: T): Omit<T, typeof RESPONSE_CACHE_CONFIG_GENERATION | typeof OUTPUT_GUARD_CONFIG_GENERATION | typeof CODEX_IMAGES_DEFAULT_MAIN_MODEL | typeof CODEX_EGRESS | typeof CODEX_CLIENT_VERSIONS | typeof IMPORT_TRAINING_OPT_OUT> {
  const payload = { ...settings };
  Reflect.deleteProperty(payload, RESPONSE_CACHE_CONFIG_GENERATION);
  Reflect.deleteProperty(payload, OUTPUT_GUARD_CONFIG_GENERATION);
  Reflect.deleteProperty(payload, CODEX_IMAGES_DEFAULT_MAIN_MODEL);
  Reflect.deleteProperty(payload, CODEX_EGRESS);
  Reflect.deleteProperty(payload, CODEX_CLIENT_VERSIONS);
  Reflect.deleteProperty(payload, IMPORT_TRAINING_OPT_OUT);
  return payload;
}
