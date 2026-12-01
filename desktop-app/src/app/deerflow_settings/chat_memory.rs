use super::*;
use serde::Deserialize;

const PAGE_SIZE: usize = 12;

#[derive(Clone, Deserialize)]
struct Fact {
    id: String,
    scope: String,
    revision: i64,
    content: String,
    #[serde(default)]
    updated_at: Option<DateTime<Utc>>,
    #[serde(default)]
    source: Value,
}

#[derive(Default, Deserialize)]
struct Facts {
    facts: Vec<Fact>,
}

#[derive(Default, Deserialize)]
struct Snapshot {
    memory: Facts,
    #[serde(default)]
    pending_supported: bool,
    #[serde(skip)]
    proposals: Vec<Proposal>,
    #[serde(default)]
    workspace: String,
    #[serde(default)]
    auto_learning: Option<bool>,
    #[serde(default)]
    truncated: bool,
}

#[derive(Deserialize)]
struct Proposal {
    proposal_id: String,
    version: i64,
    status: String,
    input_id: String,
    #[serde(default)]
    receipt: Value,
    decision: Decision,
    expires_at: DateTime<Utc>,
    #[serde(default)]
    target_content: Option<String>,
}

#[derive(Deserialize)]
struct Decision {
    action: String,
    scope: String,
    source_kind: String,
    #[serde(default)]
    content: String,
    #[serde(default)]
    fact_id: String,
    #[serde(default)]
    expected_revision: i64,
}

impl Proposal {
    fn can_confirm(&self) -> bool {
        self.status == "pending"
            && match self.decision.action.as_str() {
                "create" => !self.decision.content.is_empty(),
                "update" => self.target_content.is_some() && !self.decision.content.is_empty(),
                "forget" => self.target_content.is_some(),
                _ => false,
            }
    }

    fn request(&self, session: &str, confirm: bool) -> Value {
        json!({"operation": if confirm { "memory.pending.confirm" } else { "memory.pending.cancel" },
               "session_id": session, "proposal_id": self.proposal_id, "expected_version": self.version})
    }
}

fn management_data(
    client: &waku_client::DaemonClient,
    request: Value,
) -> Result<Value, &'static str> {
    let mut reply = memory_management::envelope(client.clone(), request)
        .map_err(|_| "未收到服务响应，请重新连接并刷新核对。")?;
    if reply["ok"] != true {
        return Err(match reply["code"].as_str() {
            Some("proposal_conflict") => "这条提案已改变，可能已在其他设备处理。请刷新核对。",
            Some("proposal_not_found") => "本聊天中找不到这条提案，请刷新核对。",
            Some("memory_conflict") => "这条记忆已更新。请保留草稿，取消编辑后刷新并核对最新正文。",
            Some("busy") => "后台仍有任务，请在任务结束后重试。",
            _ => "服务未完成本次操作，请刷新核对当前状态。",
        });
    }
    Ok(reply["data"].take())
}

fn decision_message(data: &Value, proposal_id: &str) -> Result<&'static str, &'static str> {
    let proposal = &data["proposal"];
    if proposal["proposal_id"] != proposal_id {
        return Err("提案回执无法与本次操作对应，请刷新核对。");
    }
    outcome_message(proposal["status"].as_str(), &proposal["receipt"])
}

fn outcome_message(status: Option<&str>, receipt: &Value) -> Result<&'static str, &'static str> {
    match status {
        Some("confirmed")
            if !receipt["operation_id"]
                .as_str()
                .is_some_and(|id| !id.is_empty())
                || !receipt["fact_id"].as_str().is_some_and(|id| !id.is_empty())
                || !receipt["revision"].as_i64().is_some_and(|rev| rev > 0) =>
        {
            Err("未收到完整的记忆操作回执，请刷新核对。")
        }
        Some("confirmed") => match receipt["status"].as_str() {
            Some("saved" | "updated") => Ok("已确认，记忆已保存。"),
            Some("forgotten") => Ok("已确认，记忆已删除。"),
            Some("unchanged") => Ok("已确认，记忆内容与现有条目一致。"),
            _ => Err("未收到可核实的记忆写入回执，请刷新核对。"),
        },
        Some("cancelled") => Ok("提案已取消。"),
        Some("expired") => Ok("提案已过期，请重新提出记忆更改。"),
        Some("conflict") => Ok("原记忆已改变，请核对最新记忆后重新提交。"),
        _ => Err("未收到可核实的提案结果，请刷新核对。"),
    }
}

fn read_snapshot(
    client: &waku_client::DaemonClient,
    data: Value,
    pending_list: Value,
    targets: &[(String, String)],
) -> Result<Snapshot, &'static str> {
    let mut snapshot: Snapshot =
        serde_json::from_value(data).map_err(|_| "服务返回的记忆数据无法读取，请刷新核对。")?;
    snapshot.memory.facts.retain(|fact| {
        if targets.is_empty() {
            fact.scope == "workspace"
        } else {
            targets
                .iter()
                .any(|(scope, id)| scope == &fact.scope && id == &fact.id)
        }
    });
    if snapshot.pending_supported {
        let mut result = management_data(client, pending_list)?;
        snapshot.proposals = serde_json::from_value(result["proposals"].take())
            .map_err(|_| "待确认提案暂时无法读取，请刷新。")?;
    }
    Ok(snapshot)
}

pub(in crate::app) struct ChatMemory {
    visit: Uuid,
    session: String,
    title: String,
    targets: Vec<(String, String)>,
    proposal_ids: Vec<String>,
    snapshot: Snapshot,
    page: usize,
    loading: bool,
    form: Option<(Fact, bool)>,
    pub(super) message: Option<String>,
}

fn receipt_links(raw: Option<&str>) -> (Vec<(String, String)>, Vec<String>) {
    let mut targets = Vec::new();
    let mut proposals = Vec::new();
    let Some(raw) = raw.filter(|s| s.len() <= 256 * 1024) else {
        return (targets, proposals);
    };
    let mut add = |v: &Value, field: &str| {
        if let (Some(scope @ ("global" | "workspace")), Some(id)) =
            (v["scope"].as_str(), v[field].as_str())
            && !id.is_empty()
            && id.len() <= 256
        {
            let target = (scope.to_owned(), id.to_owned());
            if targets.len() < 12 && !targets.contains(&target) {
                targets.push(target);
            }
        }
    };
    // ACP presents each native content block as a wrapped JSON object, with
    // blank lines between blocks. Other clients supply the result directly.
    for block in serde_json::Deserializer::from_str(raw)
        .into_iter::<Value>()
        .flatten()
    {
        let result = if block["type"] == "content" {
            let Some(inner) = block
                .pointer("/content/text")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
            else {
                continue;
            };
            inner
        } else {
            block
        };
        let row = result.get("proposal").unwrap_or(&result);
        let choices = result["proposals"].as_array().into_iter().flatten();
        for candidate in std::iter::once(row).chain(choices) {
            if let Some(id) = candidate["proposal_id"].as_str()
                && !id.is_empty()
                && id.len() <= 256
                && proposals.len() < 32
                && !proposals.iter().any(|seen| seen == id)
            {
                proposals.push(id.to_owned());
            }
        }
        if row["status"] == "confirmed"
            && matches!(
                row["receipt"]["status"].as_str(),
                Some("saved" | "updated" | "unchanged")
            )
        {
            add(&row["receipt"], "fact_id");
        }
        if let Some(hits) = result["hits"].as_array() {
            for hit in hits.iter().take(12) {
                add(hit, "id");
            }
        } else {
            add(&result, "fact_id");
        }
    }
    (targets, proposals)
}

impl ChatMemory {
    fn pending_list(&self) -> Value {
        let mut request = json!({"operation":"memory.pending.list","session_id":self.session});
        if !self.proposal_ids.is_empty() {
            request["proposal_ids"] = json!(self.proposal_ids);
        }
        request
    }

    fn list(&self) -> Value {
        let mut request = json!({"operation":"memory.get","session_id":self.session});
        if self.targets.is_empty() {
            request["scope"] = json!("workspace");
        } else {
            request["targets"] = Value::Array(
                self.targets
                    .iter()
                    .map(|(scope, id)| json!({"scope":scope,"fact_id":id}))
                    .collect(),
            );
        }
        request
    }
}

impl Waku {
    pub(in crate::app) fn open_chat_memory(&mut self, raw: Option<&str>, cx: &mut Context<Self>) {
        let Some((_, session, title)) = missing_session_context(self.selected_session()) else {
            return;
        };
        self.settings_page = Some(SettingsPage::DeerFlowMemory);
        self.daemon_token_revealed = false;
        self.settings_scroll.set_offset(gpui::Point::default());
        let (targets, proposal_ids) = receipt_links(raw);
        self.deerflow_settings.chat_memory = Some(ChatMemory {
            visit: Uuid::new_v4(),
            session,
            title,
            targets,
            proposal_ids,
            snapshot: Snapshot::default(),
            page: 0,
            loading: false,
            form: None,
            message: None,
        });
        self.refresh_chat_memory(cx);
    }

    fn refresh_chat_memory(&mut self, cx: &mut Context<Self>) {
        if let Some(chat) = self.deerflow_settings.chat_memory.as_ref() {
            self.chat_memory_request(chat.list(), cx);
        }
    }

    fn submit_chat_memory(&mut self, cx: &mut Context<Self>) {
        let Some(chat) = self.deerflow_settings.chat_memory.as_mut() else {
            return;
        };
        let Some((item, deleting)) = &chat.form else {
            return;
        };
        let mut request = json!({
            "operation": if *deleting { "memory.delete" } else { "memory.edit" },
            "session_id": chat.session, "scope":"workspace",
            "fact_id": item.id, "expected_revision": item.revision,
        });
        if !*deleting {
            let text = self
                .deerflow_settings
                .chat_memory_input
                .read(cx)
                .content()
                .trim();
            if text.is_empty() || text.len() > 8192 {
                chat.message = Some("请输入正文，最多 8192 个 UTF-8 字节。".into());
                cx.notify();
                return;
            }
            request["content"] = Value::String(text.into());
        }
        self.chat_memory_request(request, cx);
    }

    fn chat_memory_request(&mut self, request: Value, cx: &mut Context<Self>) {
        let Some(chat) = self.deerflow_settings.chat_memory.as_mut() else {
            return;
        };
        if chat.loading || request["session_id"] != chat.session {
            return;
        }
        let visit = chat.visit;
        let targets = chat.targets.clone();
        let pending_list = chat.pending_list();
        let list = chat.list();
        let mutation = request["operation"] != "memory.get";
        let proposal_id = request["proposal_id"].as_str().map(str::to_owned);
        let attempted = proposal_id.clone();
        chat.loading = true;
        chat.message = None;
        let client = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    let mut notice = None;
                    let result = (|| {
                        let mut data = management_data(&client, request)?;
                        if mutation {
                            notice = Some(if let Some(id) = &proposal_id {
                                decision_message(&data, id)?
                            } else {
                                "更改已保存。"
                            });
                            if proposal_id.is_some() || !targets.is_empty() {
                                data = management_data(&client, list)?;
                            }
                        }
                        read_snapshot(&client, data, pending_list, &targets)
                    })();
                    (notice, result)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let Some(chat) = this
                    .deerflow_settings
                    .chat_memory
                    .as_mut()
                    .filter(|chat| chat.visit == visit)
                else {
                    return;
                };
                chat.loading = false;
                let (notice, result) = result;
                if notice.is_some() {
                    chat.form = None;
                }
                match result {
                    Ok(snapshot) => {
                        chat.snapshot = snapshot;
                        chat.page = 0;
                        chat.message = notice.map(str::to_owned);
                    }
                    Err(message) => {
                        // A second client may have resolved these while disconnected.
                        chat.snapshot.proposals.clear();
                        if let Some(id) = attempted {
                            if chat.proposal_ids.is_empty() {
                                chat.proposal_ids.push(id);
                            }
                        }
                        chat.message = Some(match notice {
                            Some(known) => format!("{known} 列表尚未刷新。{message}"),
                            None => message.into(),
                        })
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    pub(in crate::app) fn render_chat_memory(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let chat = self
            .deerflow_settings
            .chat_memory
            .as_ref()
            .expect("chat memory view");
        let busy = chat.loading;
        let editing = chat.form.is_some();
        let locked = busy || editing;
        let mut header = df_group(theme).child(df_label(
            "本聊天与项目记忆",
            format!("{} · {}", chat.title, chat.snapshot.workspace),
            theme,
        ));
        let mut actions = div()
            .flex()
            .flex_wrap()
            .gap(px(6.0))
            .child(df_button(
                "chat-memory-refresh",
                "刷新",
                locked,
                false,
                theme,
                cx,
                |this, _, cx| this.refresh_chat_memory(cx),
            ))
            .child(df_button(
                "chat-memory-global",
                "全局记忆",
                locked,
                false,
                theme,
                cx,
                |this, _, cx| {
                    this.open_settings_page(SettingsPage::DeerFlowMemory, cx);
                },
            ));
        if !chat.targets.is_empty() || !chat.proposal_ids.is_empty() {
            actions = actions.child(df_button(
                "chat-memory-all",
                "查看全部提案和项目记忆",
                locked,
                false,
                theme,
                cx,
                |this, _, cx| {
                    if let Some(chat) = this.deerflow_settings.chat_memory.as_mut() {
                        chat.targets.clear();
                        chat.proposal_ids.clear();
                    }
                    this.refresh_chat_memory(cx);
                },
            ));
        }
        header = header.child(actions);
        if let Some(enabled) = chat.snapshot.auto_learning {
            let session = chat.session.clone();
            header = header.child(df_label("本聊天自动学习","设置从下一条输入起生效。你仍可召回记忆，也可以明确要求保存。",theme))
                .child(df_button("chat-memory-learning", if enabled {"已开启 · 点击关闭"} else {"已关闭 · 点击开启"},
                    locked,enabled,theme,cx,move |this,_,cx| {
                        this.chat_memory_request(json!({"operation":"memory.session.learning","session_id":session,"enabled":!enabled}),cx);
                    }));
        }
        if let Some(text) = &chat.message {
            header = header.child(df_label("操作结果", text.clone(), theme));
        }
        if busy {
            header = header.child(df_label("正在等待记忆服务…", "", theme));
        } else if chat.snapshot.truncated {
            header = header.child(df_label(
                "当前列表仅显示部分记忆",
                "结果达到服务列表上限。",
                theme,
            ));
        }
        let mut body = div().flex().flex_col().gap(px(12.0)).child(header);
        if chat.snapshot.pending_supported {
            let mut matched = false;
            let mut group_sizes = std::collections::HashMap::new();
            for proposal in chat
                .snapshot
                .proposals
                .iter()
                .filter(|p| p.status == "pending")
            {
                *group_sizes.entry(&proposal.input_id).or_insert(0usize) += 1;
            }
            for proposal in &chat.snapshot.proposals {
                if !chat.proposal_ids.is_empty()
                    && !chat.proposal_ids.contains(&proposal.proposal_id)
                {
                    continue;
                }
                matched = true;
                if proposal.status != "pending" {
                    let result = outcome_message(Some(&proposal.status), &proposal.receipt)
                        .unwrap_or("暂时无法核实提案结果，请刷新。");
                    body = body.child(df_group(theme).child(df_label(
                        result,
                        proposal.proposal_id.clone(),
                        theme,
                    )));
                    continue;
                }
                let decision = &proposal.decision;
                let action = match decision.action.as_str() {
                    "create" => "新增记忆",
                    "update" => "更正记忆",
                    "forget" => "删除记忆",
                    _ => "未知操作",
                };
                let source = match decision.source_kind.as_str() {
                    "current_user" => "用户消息",
                    "previous_user" => "先前的用户消息",
                    "previous_assistant" => "先前的助手回复",
                    _ => "外部内容",
                };
                let expires = proposal
                    .expires_at
                    .with_timezone(&Local)
                    .format("%Y-%m-%d %H:%M");
                let mut card = df_group(theme).child(df_label(
                    format!("待确认 · {action}"),
                    format!(
                        "{} · {source} · {expires} 前有效 · {}",
                        memory_management::scope_label(&decision.scope),
                        proposal.proposal_id
                    ),
                    theme,
                ));
                if group_sizes.get(&proposal.input_id).copied().unwrap_or(0) > 1 {
                    card = card.child(df_label(
                        "请选择一个方案",
                        "确认这一项会取消同一请求的其他备选方案。",
                        theme,
                    ));
                }
                if !decision.fact_id.is_empty() {
                    card = card.child(df_label(
                        format!("原记忆 · 版本 {}", decision.expected_revision),
                        proposal
                            .target_content
                            .as_deref()
                            .unwrap_or("原记忆已被更改或删除。")
                            .to_owned(),
                        theme,
                    ));
                }
                if !decision.content.is_empty() {
                    card = card.child(df_label("提议保存的正文", decision.content.clone(), theme));
                }
                if decision.action == "forget" {
                    card = card.child(df_label(
                        "遗忘范围",
                        memory_management::FORGET_NOTICE,
                        theme,
                    ));
                }
                let mut buttons = div().flex().gap(px(6.0));
                for (confirm, label) in [(true, "确认"), (false, "取消提案")] {
                    let request = proposal.request(&chat.session, confirm);
                    buttons = buttons.child(df_button(
                        SharedString::from(format!(
                            "chat-memory-proposal-{confirm}-{}",
                            proposal.proposal_id
                        )),
                        label,
                        locked || (confirm && !proposal.can_confirm()),
                        confirm,
                        theme,
                        cx,
                        move |this, _, cx| this.chat_memory_request(request.clone(), cx),
                    ));
                }
                body = body.child(card.child(buttons));
            }
            if !matched && !chat.proposal_ids.is_empty() && !busy && chat.message.is_none() {
                body = body.child(df_group(theme).child(df_label(
                    "本聊天中找不到这次提案",
                    "可刷新查看本聊天的最新状态。",
                    theme,
                )));
            }
        }
        if let Some((fact, deleting)) = &chat.form {
            let delete = *deleting;
            let mut form = df_group(theme).child(df_label(
                if delete {
                    "删除项目记忆？"
                } else {
                    "更正项目记忆"
                },
                fact.content.clone(),
                theme,
            ));
            if delete {
                form = form.child(df_label(
                    "遗忘范围",
                    memory_management::FORGET_NOTICE,
                    theme,
                ));
            } else {
                form = form.child(
                    div()
                        .h(px(100.0))
                        .overflow_hidden()
                        .p(px(8.0))
                        .bg(theme.inset)
                        .child(self.deerflow_settings.chat_memory_input.clone()),
                );
            }
            form = form.child(
                div()
                    .flex()
                    .gap(px(6.0))
                    .child(df_button(
                        "chat-memory-save",
                        if delete {
                            "确认删除"
                        } else {
                            "保存更正"
                        },
                        busy,
                        true,
                        theme,
                        cx,
                        |this, _, cx| this.submit_chat_memory(cx),
                    ))
                    .child(df_button(
                        "chat-memory-cancel",
                        "取消",
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            if let Some(chat) = this.deerflow_settings.chat_memory.as_mut() {
                                chat.form = None;
                            }
                            cx.notify();
                        },
                    )),
            );
            body = body.child(form);
        }
        let facts = &chat.snapshot.memory.facts;
        if facts.is_empty() && !busy {
            body = body.child(df_group(theme).child(df_label(
                if chat.targets.is_empty() {
                    "当前项目暂无可显示的记忆"
                } else {
                    "当前列表未找到本次引用的记忆"
                },
                "",
                theme,
            )));
        }
        for fact in facts.iter().skip(chat.page * PAGE_SIZE).take(PAGE_SIZE) {
            let when = fact
                .updated_at
                .map(|t| t.with_timezone(&Local).format("%Y-%m-%d %H:%M").to_string())
                .unwrap_or_else(|| "未记录".into());
            let meta = format!(
                "{} · {} · 更新于 {when}",
                memory_management::scope_label(&fact.scope),
                memory_management::source_label(&fact.source)
            );
            let mut row = df_group(theme).child(df_label(fact.content.clone(), meta, theme));
            if fact.scope == "workspace" {
                let mut buttons = div().flex().gap(px(6.0));
                for (action, label, delete) in [("edit", "更正", false), ("delete", "删除…", true)]
                {
                    let item = fact.clone();
                    buttons = buttons.child(df_button(
                        SharedString::from(format!("chat-memory-{action}-{}", fact.id)),
                        label,
                        locked,
                        false,
                        theme,
                        cx,
                        move |this, window, cx| {
                            if let Some(chat) = this.deerflow_settings.chat_memory.as_mut() {
                                chat.form = Some((item.clone(), delete));
                                chat.message = None;
                                if !delete {
                                    this.deerflow_settings.chat_memory_input.update(
                                        cx,
                                        |input, cx| {
                                            input.set_content(item.content.clone(), cx);
                                            input.focus_handle(cx).focus(window, cx);
                                        },
                                    );
                                }
                                this.settings_scroll.set_offset(gpui::Point::default());
                                cx.notify();
                            }
                        },
                    ));
                }
                row = row.child(buttons);
            } else if fact.scope == "global" {
                let id = fact.id.clone();
                row = row.child(df_button(
                    SharedString::from(format!("chat-memory-open-{id}")),
                    "管理这条全局记忆",
                    locked,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.locate_global_memory(id.clone(), cx),
                ));
            }
            body = body.child(row);
        }
        let next = (chat.page + 1) * PAGE_SIZE < facts.len();
        if chat.page > 0 || next {
            let mut pages = div().flex().gap(px(6.0));
            for (id, label, disabled, page) in [
                (
                    "chat-memory-prev",
                    "上一页",
                    chat.page == 0,
                    chat.page.saturating_sub(1),
                ),
                ("chat-memory-next", "下一页", !next, chat.page + 1),
            ] {
                pages = pages.child(df_button(
                    id,
                    label,
                    locked || disabled,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        if let Some(chat) = this.deerflow_settings.chat_memory.as_mut() {
                            chat.page = page;
                        }
                        cx.notify();
                    },
                ));
            }
            body = body.child(pages);
        }
        body.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn locating_a_saved_fact_queries_its_exact_id_in_the_current_session() {
        let mut state = ChatMemory {
            visit: Uuid::nil(),
            session: "s1".into(),
            title: String::new(),
            targets: vec![],
            proposal_ids: vec![],
            snapshot: Snapshot::default(),
            page: 0,
            loading: false,
            form: None,
            message: None,
        };
        assert_eq!(
            state.list(),
            json!({"operation":"memory.get","scope":"workspace","session_id":"s1"})
        );
        state.targets.push(("global".into(), "g".into()));
        assert_eq!(
            state.pending_list(),
            json!({"operation":"memory.pending.list","session_id":"s1"})
        );
        state.proposal_ids.push("p1".into());
        assert_eq!(
            state.pending_list(),
            json!({"operation":"memory.pending.list","session_id":"s1","proposal_ids":["p1"]})
        );
        assert_eq!(
            state.list(),
            json!({"operation":"memory.get","session_id":"s1","targets":[{"scope":"global","fact_id":"g"}]})
        );
    }

    #[test]
    fn links_follow_receipted_ids_and_scopes() {
        assert_eq!(
            receipt_links(Some(
                r#"{"hits":[{"scope":"workspace","id":"p"},{"scope":"global","id":"g"},{"scope":"global","id":"g"}]}"#
            )).0,
            vec![
                ("workspace".into(), "p".into()),
                ("global".into(), "g".into())
            ]
        );
        assert_eq!(
            receipt_links(Some(
                r#"{"status":"saved","scope":"workspace","fact_id":"f"}"#
            ))
            .0,
            vec![("workspace".into(), "f".into())]
        );
        assert!(receipt_links(Some("not a receipt")).0.is_empty());
        let wrapped = json!({"type":"content","content":{"type":"text","text":r#"{"scope":"workspace","fact_id":"f"}"#}});
        assert_eq!(
            receipt_links(Some(&wrapped.to_string())).0,
            vec![("workspace".into(), "f".into())]
        );
    }

    #[test]
    fn pending_memory_decisions_bind_the_reviewed_id_and_version() {
        let entry = json!({"proposal_id":"p1","version":1,"status":"pending","input_id":"i","expires_at":"2026-12-01T12:00:00Z",
            "decision":{"action":"forget","scope":"workspace","source_kind":"current_user","fact_id":"f","expected_revision":3},
            "target_content":"原项目约定"});
        let wrapped = json!({"type":"content","content":{"type":"text","text":json!({"proposals":[entry.clone()]}).to_string()}});
        assert_eq!(
            receipt_links(Some(&wrapped.to_string())),
            (vec![], vec!["p1".to_owned()])
        );
        let proposal: Proposal = serde_json::from_value(entry).unwrap();
        assert!(proposal.can_confirm());
        let mut stale: Proposal = serde_json::from_value(json!({"proposal_id":"p2","version":1,"status":"pending","input_id":"i","expires_at":"2026-12-01T12:00:00Z","decision":{"action":"forget","scope":"workspace","source_kind":"current_user","fact_id":"gone","expected_revision":1}})).unwrap();
        assert!(!stale.can_confirm());
        stale.decision.action = "create".into();
        assert!(!stale.can_confirm());
        for (confirm, operation) in [
            (true, "memory.pending.confirm"),
            (false, "memory.pending.cancel"),
        ] {
            assert_eq!(
                proposal.request("s", confirm),
                json!({"operation":operation,"session_id":"s","proposal_id":"p1","expected_version":1})
            );
        }
        let outcome = |id: &str, status: &str, receipt: &str| {
            decision_message(
                &json!({"proposal":{"proposal_id":id,"status":status,"receipt":{"status":receipt,"operation_id":"op","fact_id":"f","revision":2}}}),
                "p1",
            )
        };
        assert!(outcome("p1", "pending", "").is_err());
        assert!(outcome("p1", "confirmed", "").is_err());
        assert!(outcome("other", "confirmed", "saved").is_err());
        assert!(outcome("p1", "confirmed", "forgotten").is_ok());
        assert!(outcome("p1", "confirmed", "superseded").is_err());
        assert!(outcome_message(Some("confirmed"), &json!({"status":"saved"})).is_err());
        for (receipt, facts) in [
            ("saved", vec![("global".into(), "f".into())]),
            ("forgotten", vec![]),
        ] {
            let native = json!({"proposal_id":"p1","status":"confirmed","receipt":{"operation_id":"op","scope":"global","status":receipt,"fact_id":"f","revision":2}});
            assert_eq!(
                receipt_links(Some(&native.to_string())),
                (facts, vec!["p1".to_owned()])
            );
        }
        assert!(outcome("p1", "expired", "").is_ok());
        let legacy: Snapshot = serde_json::from_value(json!({"memory":{"facts":[]}})).unwrap();
        assert!(!legacy.pending_supported);
    }
}
