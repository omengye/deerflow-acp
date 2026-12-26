//! Format the bounded, non-secret daemon projection once on status arrival.
use super::*;

pub(super) struct Row {
    pub(super) section: Section,
    pub(super) overview: bool,
    pub(super) label: SharedString,
    pub(super) value: SharedString,
}

pub(super) fn read(status: &Value) -> Vec<Row> {
    let settings = &status["applied_settings"];
    if status["running"] != true
        || settings["version"] != "deerflow-applied-settings-v1"
        || settings["applies_to"] != "new_sessions_and_tasks"
        || settings["fields"]
            .as_object()
            .is_none_or(|fields| fields.len() > 96)
    {
        return Vec::new();
    }
    let mut rows = Vec::new();
    for (path, label, section, overview) in [
        ("/runtime/model_name", crate::i18n::label("deerflow.effective.model"), Section::Models, true),
        ("/runtime/auxiliary_model", crate::i18n::label("deerflow.runtime.auxiliary_model"), Section::Runtime, false),
        (
            "/runtime/provider",
            crate::i18n::label("deerflow.effective.provider"),
            Section::Models,
            false,
        ),
        (
            "/runtime/max_active_connections",
            crate::i18n::label("deerflow.effective.connections"),
            Section::Runtime,
            false,
        ),
        (
            "/runtime/max_active_runs",
            crate::i18n::label("deerflow.effective.foreground"),
            Section::Runtime,
            true,
        ),
        (
            "/runtime/run_timeout_seconds",
            crate::i18n::label("deerflow.runtime.timeout"),
            Section::Runtime,
            true,
        ),
        (
            "/runtime/queue_timeout_seconds",
            crate::i18n::label("deerflow.runtime.queue_timeout"),
            Section::Runtime,
            false,
        ),
        (
            "/runtime/permission_mode",
            crate::i18n::label("deerflow.effective.approval"),
            Section::Tools,
            true,
        ),
        ("/runtime/permission_audit_retention_days",crate::i18n::label("deerflow.audit.days"),Section::Audit,false),
        ("/runtime/permission_audit_max_records",crate::i18n::label("deerflow.audit.max"),Section::Audit,false),
        (
            "/runtime/permission_review_model",
            crate::i18n::label("deerflow.tools.review_model"),
            Section::Tools,
            true,
        ),
        (
            "/runtime/tool_allowlist",
            crate::i18n::label("deerflow.tools.allowlist"),
            Section::Tools,
            false,
        ),
        (
            "/runtime/tool_denylist",
            crate::i18n::label("deerflow.tools.denylist"),
            Section::Tools,
            false,
        ),
        (
            "/runtime/max_run_tokens",
            crate::i18n::label("deerflow.effective.tokens"),
            Section::Runtime,
            false,
        ),
        (
            "/runtime/max_model_calls",
            crate::i18n::label("deerflow.effective.model_calls"),
            Section::Runtime,
            false,
        ),
        (
            "/runtime/max_tool_calls",
            crate::i18n::label("deerflow.effective.tool_calls"),
            Section::Runtime,
            false,
        ),
        ("/memory/enabled", crate::i18n::label("deerflow.effective.memory"), Section::Memory, true),
        (
            "/memory/extraction_enabled",
            crate::i18n::label("deerflow.effective.extraction"),
            Section::Memory,
            false,
        ),
        ("/memory/mode", crate::i18n::label("deerflow.effective.mode"), Section::Memory, false),
        (
            "/memory/injection_enabled",
            crate::i18n::label("deerflow.effective.injection"),
            Section::Memory,
            false,
        ),
        (
            "/memory/retrieval_enabled",
            crate::i18n::label("deerflow.search_fields.retrieval"),
            Section::Memory,
            false,
        ),
        (
            "/runtime/memory_scope",
            crate::i18n::label("deerflow.memory.scope"),
            Section::Memory,
            false,
        ),
        (
            "/sandbox/provider",
            crate::i18n::label("deerflow.effective.environment"),
            Section::Tools,
            true,
        ),
        (
            "/sandbox/enabled",
            crate::i18n::label("deerflow.effective.environment_enabled"),
            Section::Tools,
            false,
        ),
        (
            "/sandbox/allow_shell",
            crate::i18n::label("deerflow.effective.scripts"),
            Section::Tools,
            false,
        ),
        (
            "/sandbox/allow_host_tools",
            crate::i18n::label("deerflow.effective.host"),
            Section::Tools,
            false,
        ),
        (
            "/mcp/allowed_command_count",
            crate::i18n::label("deerflow.effective.mcp_commands"),
            Section::Tools,
            false,
        ),
        (
            "/mcp/allow_http",
            crate::i18n::label("deerflow.effective.http"),
            Section::Tools,
            false,
        ),
        (
            "/mcp/allow_sse",
            crate::i18n::label("deerflow.effective.sse"),
            Section::Tools,
            false,
        ),
        (
            "/skills/include_global",
            crate::i18n::label("deerflow.effective.global_skills"),
            Section::SkillCenter,
            false,
        ),
        (
            "/skills/source_count",
            crate::i18n::label("deerflow.effective.sources"),
            Section::SkillCenter,
            false,
        ),
        (
            "/skills/managed_source_count",
            crate::i18n::label("deerflow.effective.managed"),
            Section::SkillCenter,
            false,
        ),
        (
            "/skills/model_submission_enabled",
            crate::i18n::label("deerflow.effective.candidates"),
            Section::SkillCenter,
            false,
        ),
        ("/subagents/enabled", crate::i18n::label("deerflow.effective.subagents"), Section::Agents, true),
        (
            "/subagents/max_concurrent",
            crate::i18n::label("deerflow.effective.concurrency"),
            Section::Agents,
            false,
        ),
        (
            "/subagents/background_workers",
            crate::i18n::label("deerflow.effective.background"),
            Section::Agents,
            false,
        ),
    ] {
        push_row(
            &mut rows,
            &settings["fields"][path],
            path,
            label,
            section,
            overview,
        );
    }
    // Only the explicit non-secret allowlist is formatted. This runs when a
    // status response arrives, not during render. Omitted role keys inherit
    // the host/parent defaults; these are loaded overrides, not task grants.
    read_groups(&mut rows, &settings["roles"], true);
    read_groups(&mut rows, &settings["tools"], false);
    rows
}

fn read_groups(rows: &mut Vec<Row>, value: &Value, roles: bool) {
    let Some(groups) = value
        .as_array()
        .filter(|groups| groups.len() <= if roles { 64 } else { 13 })
    else {
        return;
    };
    let role_fields = [
        ("model", crate::i18n::label("deerflow.settings.model")),
        ("reasoning_effort", crate::i18n::label("deerflow.search_fields.effort")),
        ("timeout_seconds", crate::i18n::label("deerflow.search.timeout")),
        ("model_settings/temperature", crate::i18n::label("deerflow.effective.temperature")),
        ("model_settings/max_tokens", crate::i18n::label("deerflow.effective.output")),
        ("tools", crate::i18n::label("deerflow.tools.allowlist")),
        ("disallowed_tools", crate::i18n::label("deerflow.tools.denylist")),
        ("skills", crate::i18n::label("deerflow.effective.skills")),
        ("delegate_to", crate::i18n::label("deerflow.effective.roles")),
        ("system_prompt_sha256", crate::i18n::label("deerflow.effective.instructions")),
        ("description_sha256", crate::i18n::label("deerflow.effective.description")),
    ];
    let tool_fields = [
        ("timeout", crate::i18n::label("deerflow.search.timeout")),
        ("max_results", crate::i18n::label("deerflow.effective.results")),
        ("max_output_chars", crate::i18n::label("deerflow.effective.characters")),
        ("allowed_sites", crate::i18n::label("deerflow.effective.sites")),
        ("executable_sha256", crate::i18n::label("deerflow.effective.entrypoint")),
    ];
    for group in groups {
        let Some(name) = group["name"].as_str().filter(|name| {
            !name.is_empty()
                && name.len() <= 64
                && name
                    .bytes()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
        }) else {
            continue;
        };
        if group["fields"]
            .as_object()
            .is_none_or(|fields| fields.len() > 16)
        {
            continue;
        }
        let (prefix, section, fields): (String, Section, &[(&str, &str)]) = if roles {
            let kind = match group["kind"].as_str() {
                Some("agents") => crate::i18n::label("deerflow.effective.builtins"),
                Some("custom_agents") => crate::i18n::label("deerflow.effective.custom"),
                _ => continue,
            };
            (format!("{kind} {name}"), Section::Agents, &role_fields)
        } else {
            if !matches!(
                name,
                "web_search"
                    | "web_fetch"
                    | "image_search"
                    | "host_opencli"
                    | "glob"
                    | "grep"
                    | "ls"
                    | "read_file"
                    | "write_file"
                    | "str_replace"
                    | "move_path"
                    | "delete_path"
                    | "bash"
            ) {
                continue;
            }
            (tr!("deerflow.effective.tool", name = name), Section::Tools, &tool_fields)
        };
        for (key, label) in fields {
            push_row(
                rows,
                &group["fields"][*key],
                key,
                &format!("{prefix} · {label}"),
                section,
                false,
            );
        }
    }
}

fn push_row(
    rows: &mut Vec<Row>,
    field: &Value,
    path: &str,
    label: &str,
    section: Section,
    overview: bool,
) {
    let Some(value) = field.get("value") else {
        return;
    };
    let source = match field["source"].as_str() {
        Some("yaml") => crate::i18n::label("deerflow.effective.loaded"),
        Some("cli") => crate::i18n::label("deerflow.effective.override"),
        Some("default") => crate::i18n::label("deerflow.effective.default"),
        Some("legacy") => crate::i18n::label("deerflow.effective.compatibility"),
        Some("legacy_host_gate") => crate::i18n::label("deerflow.effective.legacy"),
        Some("yaml_and_cli") => crate::i18n::label("deerflow.effective.limits"),
        _ => return,
    };
    let display = match value {
        Value::String(text) if path == "/runtime/permission_mode" => {
            RuntimeMode::from_deerflow_approval(text)
                .map(crate::app::deerflow_approval::mode_label)
                .unwrap_or("Auto")
                .to_owned()
        }
        Value::Bool(true) => crate::i18n::label("common.enabled_option").to_owned(),
        Value::Bool(false) => crate::i18n::label("common.disabled_option").to_owned(),
        Value::Null => crate::i18n::label("common.inherit").to_owned(),
        Value::String(text) if text.is_empty() => crate::i18n::label("deerflow.effective.default").to_owned(),
        Value::String(text) if text.len() <= 512 => text.clone(),
        Value::Number(number)
            if number.as_f64() == Some(0.0)
                && matches!(
                    path,
                    "/runtime/run_timeout_seconds"
                        | "/runtime/queue_timeout_seconds"
                        | "/subagents/timeout_seconds"
                ) =>
        {
            crate::i18n::label("deerflow.effective.unlimited").to_owned()
        }
        Value::Number(number) => number.to_string(),
        Value::Array(items) if items.len() <= 128 => {
            let Some(items) = items.iter().map(Value::as_str).collect::<Option<Vec<_>>>() else {
                return;
            };
            let display = items.join("、");
            if display.len() > 2048 {
                return;
            }
            if items.is_empty() {
                crate::i18n::label("deerflow.effective.empty").into()
            } else {
                display
            }
        }
        _ => return,
    };
    rows.push(Row {
        section,
        overview,
        label: label.to_owned().into(),
        value: format!("{display} · {source}").into(),
    });
}

impl DeerFlowSettings {
    pub(super) fn set_status(&mut self, status: Value) {
        if skills::service_identity(&self.status) != skills::service_identity(&status)
            || self.status["applied_generation"] != status["applied_generation"]
            || self.status["config_revision"] != status["config_revision"]
        {
            self.readiness = None;
        }
        self.applied_values = read(&status);
        self.status = status;
    }
}
