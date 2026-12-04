use super::*;

const KEY: &str = "external_agents";

fn apply_status(document: &Value, status: &Value) -> &'static str {
    if status["running"] != true {
        return "服务未运行";
    }
    let saved = document["external_agents_effective_revision"]
        .as_str()
        .unwrap_or("disabled");
    let loaded = status["acp_agents_revision"].as_str().unwrap_or("disabled");
    if saved != loaded {
        return "已保存，等待应用";
    }
    if loaded == "disabled" {
        return "服务当前未启用外部 ACP 智能体";
    }
    // An active agent also inherits the daemon's saved network configuration.
    if document["config_revision"].as_str().is_none()
        || document["config_revision"] != status["config_revision"]
    {
        return "已保存，等待应用";
    }
    "已保存的 ACP 配置已生效"
}

pub(super) fn fields(state: &DeerFlowSettings, doc: &Value) -> Vec<Field> {
    let index = state.selected_external_agent;
    if doc[KEY].get(index).is_none() {
        return Vec::new();
    }
    let root = format!("/{KEY}/{index}");
    vec![
        Field::new(
            format!("{root}/enabled"),
            "启用外部 ACP 智能体",
            "Antigravity（agy）或自定义 ACP Agent",
            Kind::Bool,
        ),
        Field::new(
            format!("{root}/name"),
            "Agent 标识",
            "主智能体派单时使用的唯一名称",
            Kind::Text,
        ),
        Field::new(
            format!("{root}/command"),
            "ACP 可执行文件",
            "运行 DeerFlow 服务的主机上的绝对路径",
            Kind::Text,
        ),
        Field::new(
            format!("{root}/args"),
            "ACP 启动参数",
            "每行一个参数。Antigravity 使用 acp",
            Kind::Arguments,
        ),
        Field::new(
            format!("{root}/workspace_mode"),
            "子智能体工作目录",
            "跟随会话时使用当前项目或 worktree",
            Kind::Choice(&[("session", "跟随会话"), ("isolated", "独立目录")]),
        ),
        Field::new(
            format!("{root}/description"),
            "委派说明",
            "帮助主智能体选择合适的 Agent",
            Kind::Text,
        ),
    ]
}

impl Waku {
    pub(super) fn render_external_agents(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let doc = state.draft.as_ref().unwrap_or(&Value::Null);
        let rows = doc[KEY].as_array().map(Vec::as_slice).unwrap_or_default();
        if !doc[KEY].is_array() {
            return df_label(
                "外部 ACP 智能体",
                "当前配置服务尚未提供外部 ACP 设置。",
                theme,
            )
            .into_any_element();
        }
        let index = state.selected_external_agent;
        let row = rows.get(index);
        let editable = state.can_edit_field("/external_agents") && state.errors.is_empty();
        let mut choices = div().flex().flex_wrap().gap(px(6.0));
        for (i, agent) in rows.iter().enumerate() {
            let label = agent["name"].as_str().unwrap_or("Agent");
            let label = if label == "agy" {
                "Antigravity（agy）"
            } else {
                label
            };
            choices = choices.child(df_button(
                SharedString::from(format!("df-acp-select-{i}")),
                label.to_owned(),
                state.busy(),
                index == i,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.selected_external_agent = i;
                    this.deerflow_rebind(cx);
                    cx.notify();
                },
            ));
        }
        let mut actions = div()
            .flex()
            .flex_wrap()
            .gap(px(6.0))
            .child(df_button(
                "df-acp-add",
                "添加自定义 ACP Agent",
                !editable || rows.len() >= 16,
                false,
                theme,
                cx,
                |this, _, cx| this.change_external_agents(true, cx),
            ))
            .child(df_button(
                "df-acp-remove",
                "移除",
                !editable || row.is_none() || row.is_some_and(|item| item["name"] == "agy"),
                false,
                theme,
                cx,
                |this, _, cx| this.change_external_agents(false, cx),
            ));
        if let Some(selected) = row {
            let saved_command = state
                .saved_draft
                .as_ref()
                .and_then(|doc| doc[KEY].as_array())
                .is_some_and(|items| {
                    items.iter().any(|item| {
                        item["name"] == selected["name"]
                            && item["command"] == selected["command"]
                            && item["args"] == selected["args"]
                    })
                });
            actions = actions
                .child(df_button(
                    "df-acp-pick",
                    "选择可执行文件",
                    !editable,
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.deerflow_pick_program(Section::Agents, cx),
                ))
                .child(df_button(
                    "df-acp-probe",
                    if saved_command {
                        "测试 ACP 连接"
                    } else {
                        "保存后可测试连接"
                    },
                    !editable
                        || !saved_command
                        || selected["command"].as_str().is_none_or(str::is_empty),
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        let s = &this.deerflow_settings;
                        if let Some(agent) = s
                            .draft
                            .as_ref()
                            .and_then(|d| d[KEY].get(s.selected_external_agent))
                            .cloned()
                        {
                            this.deerflow_request("test-acp-agent", agent, cx);
                        }
                    },
                ));
        }
        let mut panel = df_group(theme)
            .child(df_label(
                "外部 ACP 智能体",
                apply_status(doc, &state.status),
                theme,
            ))
            .child(choices)
            .child(actions);
        for field in &state.fields {
            if field.path.starts_with("/external_agents/") {
                panel = panel.child(self.render_deerflow_field(field, theme, cx));
            }
        }
        panel.into_any_element()
    }

    fn change_external_agents(&mut self, add: bool, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if !state.can_edit_field("/external_agents") || !state.errors.is_empty() {
            return;
        }
        let Some(rows) = state.draft.as_mut().and_then(|d| d[KEY].as_array_mut()) else {
            return;
        };
        if add {
            if rows.len() >= 16 {
                return;
            }
            let Some(name) = (1..=17)
                .map(|i| format!("agent-{i}"))
                .find(|id| !rows.iter().any(|r| r["name"].as_str() == Some(id.as_str())))
            else {
                return;
            };
            state.selected_external_agent = rows.len();
            rows.push(json!({"name":name,"enabled":false,"command":"","args":[],"workspace_mode":"isolated","description":""}));
        } else {
            let i = state.selected_external_agent;
            if rows.get(i).is_none_or(|r| r["name"] == "agy") {
                return;
            }
            rows.remove(i);
            state.selected_external_agent = i.min(rows.len().saturating_sub(1));
        }
        state.dirty = true;
        state.edit_generation += 1;
        state.confirm_reload = false;
        state.notice = None;
        self.deerflow_rebind(cx);
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn external_agent_status_waits_for_a_proxy_only_restart() {
        let document =
            json!({"external_agents_effective_revision":"agent-list","config_revision":"new-yaml"});
        let mut live =
            json!({"running":true,"acp_agents_revision":"agent-list","config_revision":"old-yaml"});
        assert_eq!(apply_status(&document, &live), "已保存，等待应用");
        live["config_revision"] = json!("new-yaml");
        assert_eq!(apply_status(&document, &live), "已保存的 ACP 配置已生效");
    }
}
