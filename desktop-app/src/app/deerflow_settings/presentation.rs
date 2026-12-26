//! Presentation only: navigation, disclosure and search never define host grants.
use super::*;

#[derive(Clone, Copy, Default, PartialEq, Eq)]
pub(super) enum SkillCenterTab {
    #[default]
    Catalog,
    History,
}

pub(super) const ADVANCED_GROUPS: &[(Section, &str, &str)] = &[
    (
        Section::Agents,
        "deerflow.groups.agents",
        "deerflow.groups.agents_hint",
    ),
    (
        Section::Memory,
        "deerflow.groups.memory",
        "deerflow.groups.memory_hint",
    ),
    (Section::Sources, "deerflow.groups.sources", "deerflow.groups.sources_hint"),
    (
        Section::Runtime,
        "deerflow.groups.runtime",
        "deerflow.groups.runtime_hint",
    ),
    (Section::Remembered, "deerflow.review.title", "deerflow.review.hint"),
    (
        Section::Overview,
        "deerflow.groups.diagnostics",
        "deerflow.groups.diagnostics_hint",
    ),
];

// Only the outer page mounts form fields. Child pages supply their non-form
// content so GPUI never shares interaction state between duplicate field IDs.
pub(super) fn compose_settings_content(
    section: Section,
    content: Div,
    form_fields: impl FnOnce() -> AnyElement,
) -> Div {
    match section {
        Section::Common => div().child(form_fields()).child(content),
        Section::SkillCenter => content,
        _ => content.child(form_fields()),
    }
}

pub(super) fn common_fields(doc: &Value) -> Vec<Field> {
    let mut fields = vec![
        Field::new(
            "/default_model",
            crate::i18n::label("deerflow.essentials.default_model"),
            crate::i18n::label("deerflow.essentials.default_model_hint"),
            Kind::ConfiguredModelReference,
        ),
        Field::new(
            "/subagents/enabled",
            crate::i18n::label("deerflow.agents.enabled"),
            crate::i18n::label("deerflow.essentials.delegate_hint"),
            Kind::Bool,
        ),
    ];
    if doc["network"]["proxy"].is_object() {
        fields.splice(1..1, network::fields());
    }
    if doc["subagents"]["enabled"] == true {
        fields.push(Field::new(
            "/subagents/max_concurrent",
            crate::i18n::label("deerflow.essentials.concurrency"),
            crate::i18n::label("deerflow.essentials.concurrency_hint"),
            Kind::Integer,
        ));
    }
    fields.extend([
        Field::new(
            "/memory/enabled",
            crate::i18n::label("deerflow.essentials.long_term"),
            crate::i18n::label("deerflow.essentials.long_term_hint"),
            Kind::Bool,
        ),
        Field::new(
            "/skills_enabled",
            crate::i18n::label("deerflow.essentials.load_skills"),
            crate::i18n::label("deerflow.essentials.load_skills_hint"),
            Kind::Bool,
        ),
    ]);

    fields
}

fn model_field_visible(key: &str, advanced: bool) -> bool {
    advanced
        || matches!(
            key,
            "name"
                | "display_name"
                | "provider"
                | "api"
                | "model"
                | "base_url"
                | "api_key"
                | "clear_api_key"
        )
}

pub(super) fn visible_field(state: &DeerFlowSettings, field: &Field) -> bool {
    if state.search_target.as_deref() == Some(&field.path) || state.errors.contains_key(&field.path)
    {
        return true;
    }
    let key = field.path.rsplit('/').next().unwrap_or("");
    match state.section {
        Section::Models => model_field_visible(key, state.advanced),
        Section::Tools => {
            state.advanced
                || matches!(
                    field.path.as_str(),
                    "/runtime/permission_mode"
                        | "/runtime/permission_review_model"
                        | "/runtime/enable_bash"
                        | "/sandbox/allow_host_bash"
                        | "/sandbox/allow_host_tools"
                )
                || matches!(key, "api_key" | "executable")
        }
        _ => true,
    }
}

pub(super) fn field_status(state: &DeerFlowSettings, field: &Field) -> Option<&'static str> {
    let doc = state.draft.as_ref()?;
    let current = doc.pointer(&field.path)?;
    // The daemon only projects explicitly supported non-secret fields. Model
    // aliases and provider IDs are different identities, so never compare them.
    let applied = state.status["applied_settings"]["fields"]
        .get(&field.path)
        .and_then(|entry| entry.get("value"));
    if state.status["running"] == true {
        if let Some(applied) = applied {
            if current != applied
                && !(current.is_number()
                    && applied.is_number()
                    && current.as_f64() == applied.as_f64())
            {
                return Some(crate::i18n::label("deerflow.essentials.changed"));
            }
        }
    }
    if state
        .saved_draft
        .as_ref()
        .and_then(|saved| saved.pointer(&field.path))
        .is_some_and(|saved| saved != current)
    {
        Some(crate::i18n::label("deerflow.essentials.modified"))
    } else {
        None
    }
}

#[derive(Clone, Copy)]
pub(in crate::app) struct SearchSeed {
    pub(in crate::app) label: &'static str,
    pub(in crate::app) path: &'static str,
    section: Section,
    keywords: &'static str,
    tool: Option<&'static str>,
}

macro_rules! target {
    ($label:literal, $path:literal, $section:ident, $words:literal) => {
        SearchSeed {
            label: $label,
            path: $path,
            section: Section::$section,
            keywords: $words,
            tool: None,
        }
    };
}

const SEARCH_TARGETS: &[SearchSeed] = &[
    target!(
        "deerflow.search_fields.network_proxy",
        "/network/proxy/enabled",
        Common,
        "network proxy 网络 代理 socks http"
    ),
    target!(
        "deerflow.search_fields.proxy_url",
        "/network/proxy/url",
        Common,
        "proxy url 代理 地址"
    ),
    target!(
        "deerflow.search_fields.bypass",
        "/network/proxy/no_proxy",
        Common,
        "no_proxy bypass 内网 直连 绕过"
    ),
    target!(
        "deerflow.essentials.default_model",
        "/default_model",
        Common,
        "default model 默认 模型"
    ),
    target!(
        "deerflow.search_fields.subagents",
        "/subagents/enabled",
        Common,
        "subagent agent 子代理 委派"
    ),
    target!(
        "deerflow.essentials.concurrency",
        "/subagents/max_concurrent",
        Agents,
        "concurrency 并发 子代理"
    ),
    target!("deerflow.essentials.long_term", "/memory/enabled", Common, "memory 记忆"),
    target!("deerflow.essentials.load_skills", "/skills_enabled", Common, "skills 技能 启用"),
    target!(
        "deerflow.search_fields.skill_activity",
        "/skills/history",
        SkillCenter,
        "skill evolution maintenance 技能维护 自动维护 自动化设置 学习 发现 生成 评测 采用 撤回 记录 状态"
    ),
    target!(
        "deerflow.search_fields.model_url",
        "/models/*/base_url",
        Models,
        "endpoint api base url 模型 地址"
    ),
    target!("deerflow.search_fields.model_key", "/models/*/api_key", Models, "api key 密钥 模型"),
    target!(
        "deerflow.search_fields.protocol",
        "/models/*/api",
        Models,
        "responses chat completions api 模型 接口 协议"
    ),
    target!(
        "deerflow.search_fields.output_parameter",
        "/models/*/output_token_parameter",
        Models,
        "max_tokens max_completion_tokens 输出 兼容 参数"
    ),
    target!(
        "deerflow.search_fields.effort",
        "/models/*/reasoning_efforts",
        Models,
        "reasoning effort 思考 推理 强度"
    ),
    target!(
        "deerflow.search_fields.thinking_api",
        "/models/*/thinking_parameter",
        Models,
        "thinking 思考 开启 关闭 接口"
    ),
    target!(
        "deerflow.models.context",
        "/models/*/context_window",
        Models,
        "context 上下文 token"
    ),
    target!(
        "deerflow.search_fields.vision",
        "/models/*/supports_vision",
        Models,
        "vision 图片 视觉"
    ),
    target!("deerflow.search_fields.audio", "/models/*/supports_audio", Models, "audio 语音 音频 WAV MP3"),
    target!(
        "deerflow.search_fields.image_generation",
        "/models/*/supports_image_generation",
        Models,
        "image generation 图片 生图 画图"
    ),
    target!(
        "deerflow.tools.approval",
        "/runtime/permission_mode",
        Tools,
        "permission approval 工具 权限 审批"
    ),
    target!(
        "deerflow.perm_rules.remembered_title",
        "/permissions/remembered",
        Remembered,
        "remembered approvals permissions revoke 已记住的授权 权限审核 撤销授权 清空授权"
    ),
    target!(
        "deerflow.audit.title",
        "/permissions/audit",
        Audit,
        "permission audit log 权限审核日志"
    ),
    target!(
        "deerflow.runtime.auxiliary_model",
        "/runtime/auxiliary_model",
        Runtime,
        "auxiliary model tool model gap pass query rewrite 辅助模型 轻量模型 摘要补漏 检索改写"
    ),
    target!(
        "deerflow.tools.review_model",
        "/runtime/permission_review_model",
        Tools,
        "auto reviewer permission AI 审核模型 自动审批"
    ),
    target!(
        "deerflow.search_fields.commands",
        "/runtime/enable_bash",
        Tools,
        "bash powershell shell 命令 终端"
    ),
    target!(
        "deerflow.search_fields.host_permissions",
        "/sandbox/allow_host_bash",
        Tools,
        "host sandbox 主机 命令 权限 沙箱"
    ),
    target!(
        "deerflow.tools.allowlist",
        "/runtime/tool_allowlist",
        Tools,
        "allowlist 白名单 允许 工具 权限"
    ),
    target!(
        "deerflow.tools.denylist",
        "/runtime/tool_denylist",
        Tools,
        "denylist 黑名单 拒绝 工具 权限"
    ),
    SearchSeed {
        label: "deerflow.search_fields.opencli_path",
        path: "/tools/*/executable",
        section: Section::Tools,
        keywords: "opencli executable path 浏览器 路径",
        tool: Some("host_opencli"),
    },
    SearchSeed {
        label: "deerflow.search_fields.web_proxy",
        path: "/tools/*/https_proxy",
        section: Section::Tools,
        keywords: "proxy 代理 网页 网络",
        tool: Some("web_search"),
    },
    target!(
        "deerflow.search_fields.mcp",
        "/client_mcp_servers",
        MCP,
        "mcp stdio streamable http https sse 远程 端点 请求头 服务器 集成"
    ),
    target!(
        "deerflow.search_fields.timeout",
        "/subagents/timeout_seconds",
        Agents,
        "timeout 子代理 超时"
    ),
    target!(
        "deerflow.agents.depth",
        "/subagents/max_depth",
        Agents,
        "depth 嵌套 委派 层数"
    ),
    target!(
        "deerflow.search_fields.role_prompt",
        "/subagents/agents/general-purpose/system_prompt",
        Agents,
        "role prompt 角色 指令"
    ),
    target!(
        "deerflow.search_fields.auto_continue",
        "/subagents/auto_continue",
        Agents,
        "continue 自动 续跑 后台"
    ),
    target!(
        "deerflow.search_fields.retrieval",
        "/memory/retrieval_enabled",
        Memory,
        "retrieval 检索 记忆"
    ),
    target!(
        "deerflow.memory.mode",
        "/memory/mode",
        Memory,
        "mode middleware tool 记忆 接入"
    ),
    target!(
        "deerflow.memory.scope",
        "/runtime/memory_scope",
        Memory,
        "scope 工作区 会话 范围"
    ),
    target!(
        "deerflow.groups.sources",
        "/skill_sources/import_path",
        Sources,
        "source path 技能 来源 目录 导入"
    ),
    target!(
        "deerflow.search_fields.export_folder",
        "/skill_sources/export_root",
        Sources,
        "export 技能 导出 目录"
    ),
    target!(
        "deerflow.runtime.max_tasks",
        "/runtime/max_active_runs",
        Runtime,
        "parallel 并发 同时 任务"
    ),
    target!(
        "deerflow.search_fields.runtime_timeout",
        "/runtime/run_timeout_seconds",
        Runtime,
        "runtime timeout 运行 超时"
    ),
    target!(
        "deerflow.search_fields.queue_timeout",
        "/runtime/queue_timeout_seconds",
        Runtime,
        "queue 排队 超时"
    ),
    target!(
        "deerflow.runtime.token_limit",
        "/runtime/max_run_tokens",
        Runtime,
        "token budget 任务 预算 累计 限额"
    ),
    target!(
        "deerflow.runtime.model_limit",
        "/runtime/max_model_calls",
        Runtime,
        "model calls budget 模型 调用 预算 次数"
    ),
    target!(
        "deerflow.runtime.tool_limit",
        "/runtime/max_tool_calls",
        Runtime,
        "tool calls budget 工具 调用 预算 次数"
    ),
    target!(
        "deerflow.runtime.extra_instructions",
        "/runtime/prompt_overlay",
        Runtime,
        "system prompt 系统 附加 指令"
    ),
    target!(
        "deerflow.search_fields.service_status",
        "/diagnostics",
        Overview,
        "acp service log 日志 服务 诊断 运行值"
    ),
];

#[derive(Clone)]
pub(in crate::app) struct SearchTarget {
    pub(in crate::app) label: String,
    pub(in crate::app) path: String,
    section: Section,
    keywords: String,
    tool: Option<&'static str>,
}

impl SearchTarget {
    pub(in crate::app) fn key(&self) -> String {
        format!("{}:{}", self.tool.unwrap_or(""), self.path)
    }
}

pub(super) fn search_catalogue(state: &DeerFlowSettings) -> Vec<SearchTarget> {
    let mut targets: Vec<_> = SEARCH_TARGETS
        .iter()
        .map(|seed| SearchTarget {
            label: crate::i18n::label(seed.label).into(),
            path: seed.path.into(),
            section: seed.section,
            keywords: format!("{} {}", crate::i18n::label(seed.label), seed.keywords).to_lowercase(),
            tool: seed.tool,
        })
        .collect();
    let mut add = |field: Field, section: Section, tool: Option<&'static str>| {
        let path = if tool.is_some() {
            format!("/tools/*/{}", field.path.rsplit('/').next().unwrap_or(""))
        } else if let Some(model_field) = field
            .path
            .strip_prefix("/models/")
            .and_then(|path| path.split_once('/').map(|(_, field)| field))
        {
            format!("/models/*/{model_field}")
        } else {
            field.path.clone()
        };
        let keywords =
            format!("{} {} {}", field.label, field.hint, tool.unwrap_or("")).to_lowercase();
        if let Some(existing) = targets
            .iter_mut()
            .find(|target| target.path == path && target.tool == tool)
        {
            existing.keywords.push(' ');
            existing.keywords.push_str(&keywords);
        } else {
            targets.push(SearchTarget {
                label: tool.map_or_else(
                    || field.label.clone(),
                    |name| format!("{name} · {}", field.label),
                ),
                path,
                section,
                keywords,
                tool,
            });
        }
    };
    // Build once on draft hydration/selection. Only labels and explanations
    // enter the index; credentials, user values and file contents never do.
    for section in [
        Section::Common,
        Section::Models,
        Section::Agents,
        Section::Memory,
        Section::Sources,
        Section::Runtime,
        Section::Audit,
        Section::MCP,
    ] {
        for field in fields_for_section(state, section) {
            add(field, section, None);
        }
    }
    for field in fields_for_section(state, Section::Tools)
        .into_iter()
        .filter(|field| !field.path.starts_with("/tools/"))
    {
        add(field, Section::Tools, None);
    }
    let doc = state.draft.as_ref().unwrap_or(&Value::Null);
    for (index, name) in tools::NAMES.iter().enumerate() {
        for field in tools::fields(doc, index) {
            add(field, Section::Tools, Some(name));
        }
    }
    targets
}

pub(in crate::app) fn search(query: &str, state: &DeerFlowSettings) -> Vec<SearchTarget> {
    if query.is_empty() {
        return vec![];
    }
    state
        .search_catalogue
        .iter()
        .filter(|item| item.keywords.contains(query))
        .take(10)
        .cloned()
        .collect()
}

pub(super) fn page_for_section(section: Section) -> SettingsPage {
    match section {
        Section::Common => SettingsPage::DeerFlow,
        Section::Models => SettingsPage::DeerFlowModels,
        Section::Tools | Section::MCP => SettingsPage::DeerFlowTools,
        Section::SkillCenter => SettingsPage::DeerFlowSkillCenter,
        _ => SettingsPage::DeerFlowAdvanced,
    }
}

impl Waku {
    pub(in crate::app) fn deerflow_route_page(
        &mut self,
        page: SettingsPage,
        cx: &mut Context<Self>,
    ) {
        let section = match page {
            SettingsPage::DeerFlowModels => Section::Models,
            SettingsPage::DeerFlowTools => Section::Tools,
            SettingsPage::DeerFlowAdvanced => Section::Advanced,
            SettingsPage::DeerFlowSkillCenter => Section::SkillCenter,
            _ => Section::Common,
        };
        self.deerflow_select_section(section, cx);
    }

    pub(in crate::app) fn open_deerflow_skill_center(&mut self, cx: &mut Context<Self>) {
        self.open_settings_page(SettingsPage::DeerFlowSkillCenter, cx);
    }

    fn open_deerflow_skill_history(&mut self, cx: &mut Context<Self>) {
        self.deerflow_settings.skill_center_tab = SkillCenterTab::History;
        self.deerflow_settings.show_more = false;
        self.open_deerflow_skill_center(cx);
    }

    pub(in crate::app) fn deerflow_find_setting(
        &mut self,
        target: SearchTarget,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if target.section == Section::SkillCenter {
            self.open_deerflow_skill_history(cx);
            self.deerflow_settings.search_key = Some(target.key());
            return;
        }
        if target.section.is_permission_review() && target.path.starts_with("/permissions/") {
            self.open_permission_tab(target.section, window, cx);
            self.deerflow_settings.search_key = Some(target.key());
            return;
        }
        self.open_settings_page(page_for_section(target.section), cx);
        self.deerflow_settings.section = target.section;
        if target.section == Section::Audit { self.deerflow_load_audit(0,cx); }
        self.deerflow_settings.advanced = target.section != Section::MCP;
        if target.section == Section::MCP {
            self.deerflow_settings.mcp.reveal_path(&target.path);
        }
        if let Some(name) = target.tool {
            if let Some(index) = tools::NAMES.iter().position(|item| *item == name) {
                self.deerflow_settings.selected_tool = index;
            }
        }
        let path = if target.path.starts_with("/models/*/") {
            let state = &mut self.deerflow_settings;
            if let Some(doc) = state.draft.as_ref() {
                state.providers.reveal_field(doc, &target.path, state.selected_model);
            }
            state.draft.as_ref().and_then(|doc| state.providers.connection_field(doc, &target.path))
                .unwrap_or_else(|| target.path.replacen('*', &state.selected_model.to_string(), 1))
        } else if target.path.starts_with("/tools/*/") {
            tools::index(
                self.deerflow_settings
                    .draft
                    .as_ref()
                    .unwrap_or(&Value::Null),
                self.deerflow_settings.selected_tool,
            )
            .map(|index| target.path.replacen('*', &index.to_string(), 1))
            .unwrap_or_else(|| target.path.clone())
        } else if target
            .path
            .starts_with("/subagents/agents/general-purpose/")
        {
            format!(
                "{}/{}",
                self.deerflow_settings.roles.selected.root(),
                target
                    .path
                    .strip_prefix("/subagents/agents/general-purpose/")
                    .unwrap_or("system_prompt")
            )
        } else {
            target.path.clone()
        };
        self.deerflow_settings.search_target = Some(path.clone());
        self.deerflow_settings.search_key = Some(target.key());
        self.deerflow_rebind(cx);
        self.deerflow_focus_field(&path, window, cx);
        cx.notify();
    }

    pub(in crate::app) fn deerflow_focus_pending(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(path) = self.deerflow_settings.focus_pending.take() else {
            return;
        };
        if self.deerflow_settings.search_target.as_deref() == Some(&path) {
            self.deerflow_focus_field(&path, window, cx);
        }
    }

    pub(super) fn deerflow_focus_field(
        &self,
        path: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if let Some(anchor) = self.deerflow_settings.field_anchors.get(path) {
            anchor.scroll_to(window, cx);
        }
        if let Some(slot) = self
            .deerflow_settings
            .fields
            .iter()
            .find(|field| field.path == path)
            .and_then(|field| field.slot)
        {
            window.focus(&self.deerflow_settings.inputs[slot].read(cx).focus(), cx);
        }
    }

    fn deerflow_undo_draft(&mut self, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy() || self.deerflow_settings.editing_locked() {
            return;
        }
        let Some(saved) = self.deerflow_settings.saved_draft.clone() else {
            return;
        };
        let state = &mut self.deerflow_settings;
        state.draft = Some(saved);
        state.mcp.show_list();
        state.providers.reset_draft();
        state.model_metadata.reset_draft();
        state.network_probe = None;
        state.invalid_text.clear();
        state.pending_model_names.clear();
        state.roles.pending_name = None;
        state.confirm_reload = false;
        state.errors.clear();
        state.error = None;
        state.dirty = false;
        state.edit_generation += 1;
        state.notice = Some(crate::i18n::label("deerflow.save.undone").into());
        self.deerflow_rebind(cx);
        cx.notify();
    }

    pub(in crate::app) fn render_deerflow_save_bar(&self, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let provider_page = state.section == Section::Models && state.providers.selected.is_some();
        if !state.dirty && !state.needs_apply && !state.applying() && !provider_page {
            return div().into_any_element();
        }
        let theme = Theme::current(cx);
        let mut bar = div()
            .px(px(32.0))
            .py(px(12.0))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(8.0))
            .border_t_1()
            .border_color(theme.border)
            .bg(theme.surface)
            .child(
                div()
                    .flex_1()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(if state.editing_locked() {
                        crate::i18n::label("deerflow.save.waiting").to_owned()
                    } else if !state.errors.is_empty() {
                        tr!("deerflow.save.error_count", count = state.errors.len())
                    } else if state.dirty {
                        crate::i18n::label("deerflow.settings.unsaved").into()
                    } else if state.applying() && state.status["starting"] == true {
                        crate::i18n::label("deerflow.save.startup_edit").into()
                    } else if !state.needs_apply && !state.applying() {
                        crate::i18n::label("deerflow.settings.saved").into()
                    } else {
                        crate::i18n::label("deerflow.save.not_active").into()
                    }),
            );
        if state.dirty {
            bar = bar.child(df_button(
                "df-undo",
                crate::i18n::label("deerflow.save.undo"),
                !state.can_edit(),
                if provider_page {
                    SettingsButtonStyle::ModelAction
                } else {
                    false.into()
                },
                theme,
                cx,
                |this, _, cx| this.deerflow_undo_draft(cx),
            ));
        }
        if state.dirty || (provider_page && !state.needs_apply && !state.applying()) {
            let save = df_button(
                "df-save",
                if provider_page { crate::i18n::label("deerflow.save.save_apply") } else { crate::i18n::label("deerflow.save.save") },
                !state.dirty || !state.can_edit() || !state.errors.is_empty(),
                if provider_page {
                    SettingsButtonStyle::ModelEmphasis
                } else {
                    true.into()
                },
                theme,
                cx,
                |this, _, cx| this.deerflow_save_or_validate("save", cx),
            );
            bar = bar.child(save.when(provider_page, |button| {
                button.debug_selector(|| "df-provider-save".into())
            }));
        } else if state.needs_apply && !state.applying() {
            bar = bar.child(df_button(
                "df-apply",
                crate::i18n::label("deerflow.save.retry_apply"),
                state.busy(),
                if provider_page {
                    SettingsButtonStyle::ModelAction
                } else {
                    true.into()
                },
                theme,
                cx,
                |this, _, cx| this.deerflow_request("apply", json!({}), cx),
            ));
        }
        bar.into_any_element()
    }

    pub(super) fn render_deerflow_common(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let group = df_group(theme).id("df-common-evolution").child(df_label(
            crate::i18n::label("deerflow.essentials.evolution"), crate::i18n::label("deerflow.essentials.evolution_hint"), theme));
        let mut links = div().flex().flex_wrap().gap(px(6.0));
        for (section, label_key) in [
            (Section::Agents, "deerflow.essentials.manage_roles"),
            (Section::Sources, "deerflow.essentials.configure_sources"),
        ] {
            links = links.child(df_button(
                SharedString::from(format!("df-common-link-{label_key}")),
                crate::i18n::label(label_key),
                state.busy(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.open_settings_page(SettingsPage::DeerFlowAdvanced, cx);
                    this.deerflow_select_section(section, cx);
                },
            ));
        }
        links = links.child(df_button(
            "df-common-memory",
            crate::i18n::label("deerflow.session.manage_memory"),
            false,
            false,
            theme,
            cx,
            |this, _, cx| this.open_settings_page(SettingsPage::DeerFlowMemory, cx),
        ));
        links = links.child(df_button(
            "df-common-skills",
            crate::i18n::label("deerflow.essentials.evolution_history"),
            state.busy(),
            false,
            theme,
            cx,
            |this, _, cx| this.open_deerflow_skill_history(cx),
        ));
        div()
            .child(df_group(theme).child(df_label(
                crate::i18n::label("deerflow.essentials.first_use"),
                crate::i18n::label("deerflow.essentials.first_use_hint"),
                theme,
            )))
            .child(self.render_deerflow_readiness(theme, cx))
            .child(group.child(links))
            .into_any_element()
    }

    pub(super) fn render_deerflow_panel(
        &self,
        content: Div,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        if self.settings_page != Some(SettingsPage::DeerFlowAdvanced) {
            return content.into_any_element();
        }
        let state = &self.deerflow_settings;
        let mut body = div();
        let mut content = Some(content.into_any_element());
        for &(section, label_key, hint_key) in ADVANCED_GROUPS {
            let label = crate::i18n::label(label_key);
            let hint = crate::i18n::label(hint_key);
            let selected = state.section.advanced_group() == section;
            let review = section == Section::Remembered;
            let mut group = df_group(theme)
                .child(
                    df_button(
                        SharedString::from(format!("df-advanced-{label_key}")),
                        format!("{} {label}", if selected { "▾" } else { "▸" }),
                        state.busy(),
                        selected,
                        theme,
                        cx,
                        move |this, window, cx| {
                            if review && !selected {
                                this.open_permission_tab(Section::Remembered, window, cx);
                                return;
                            }
                            this.deerflow_select_section(
                                if selected { Section::Advanced } else { section },
                                cx,
                            );
                            this.settings_scroll.set_offset(gpui::Point::default());
                        },
                    )
                    .w_full()
                    .when(review && selected, |el| el.anchor_scroll(state.review_anchor.clone()))
                    .justify_start(),
                )
                .when(!review || !selected, |el| {
                    el.child(
                        div()
                            .text_size(sp(12.5))
                            .text_color(theme.text_secondary)
                            .child(hint),
                    )
                });
            if selected {
                if let Some(content) = content.take() {
                    group = group.child(content);
                }
            }
            body = body.child(group);
        }
        body.into_any_element()
    }

    pub(super) fn render_deerflow_form_fields(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        if state.section == Section::MCP {
            return self.render_deerflow_mcp_editor(theme, cx);
        }
        let mut body = div();
        if state.section == Section::Common {
            let mut group = df_group(theme);
            for field in &state.fields {
                if field.path.starts_with("/network/") {
                    continue;
                }
                group = group.child(self.render_deerflow_field(field, theme, cx));
                if field.path == "/default_model"
                    && state
                        .draft
                        .as_ref()
                        .is_some_and(|doc| doc["network"].is_object())
                {
                    body = body
                        .child(group)
                        .child(self.render_deerflow_network(theme, cx));
                    group = df_group(theme);
                }
            }
            body = body.child(group);
        } else if state.section == Section::Models && state.providers.selected.is_some() {
            if state.providers.details {
                let mut group = df_group(theme);
                for field in state.fields.iter().filter(|field| field.path.starts_with("/models/")) {
                    if !matches!(field.path.rsplit('/').next(), Some("catalog_model" | "catalog_provider" | "context_window" | "max_supported_output_tokens")) {
                        group = group.child(self.render_deerflow_field(field, theme, cx));
                    }
                }
                body = body.child(group.child(self.render_provider_model_advanced(theme, cx)));
            }
            return body.into_any_element();
        } else if !state.fields.is_empty() {
            let mut group = df_group(theme);
            for field in &state.fields {
                if !field.path.starts_with("/external_agents/") && visible_field(state, field) {
                    group = group.child(self.render_deerflow_field(field, theme, cx));
                }
            }
            body = body.child(group);
        }
        if matches!(
            state.section,
            Section::Models | Section::Tools
        ) {
            body = body.child(div().mt(px(12.0)).child(df_button(
                "df-more-parameters",
                if state.advanced {
                    crate::i18n::label("deerflow.essentials.less_options")
                } else {
                    crate::i18n::label("deerflow.essentials.more_options")
                },
                state.busy(),
                state.advanced,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_settings.advanced = !this.deerflow_settings.advanced;
                    this.deerflow_settings.search_target = None;
                    this.deerflow_rebind(cx);
                    cx.notify();
                },
            )));
        }
        body.into_any_element()
    }

}

#[cfg(test)]
#[path = "presentation_interaction_tests.rs"]
mod interaction_tests;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_dynamic_labels_exist_and_need_no_arguments() {
        let keys = SEARCH_TARGETS.iter().map(|seed| seed.label)
            .chain(ADVANCED_GROUPS.iter().flat_map(|&(_, label, hint)| [label, hint]))
            .chain(crate::app::settings::SETTINGS_PAGES.iter().map(|page| page.3));
        for key in keys {
            for locale in ["en", "zh-CN"] {
                let text = rust_i18n::t!(key, locale = locale);
                assert_ne!(text, key);
                assert!(!text.contains("%{"), "{locale} {key}");
            }
        }
    }

    #[test]
    fn model_config_name_is_visible_without_more_parameters() {
        for key in [
            "name",
            "display_name",
            "provider",
            "api",
            "model",
            "base_url",
            "api_key",
            "clear_api_key",
        ] {
            assert!(
                model_field_visible(key, false),
                "{key} should be visible by default"
            );
            assert!(model_field_visible(key, true));
        }
        for key in [
            "description",
            "supports_vision",
            "supports_audio",
            "supports_image_generation",
            "context_window",
            "reasoning_efforts",
            "thinking_parameter",
            "output_token_parameter",
        ] {
            assert!(
                !model_field_visible(key, false),
                "{key} should remain advanced"
            );
            assert!(model_field_visible(key, true));
        }
    }

    #[test]
    fn legacy_import_is_absent_from_settings_navigation_and_search() {
        assert!(
            ADVANCED_GROUPS
                .iter()
                .all(|&(_, label, _)| !rust_i18n::t!(label, locale = "zh-CN").contains("旧数据"))
        );
        assert!(SEARCH_TARGETS.iter().all(|seed| seed.path != "/legacy"));
    }
}
