//! Current installations and automatic changes. Only event handlers enqueue reads.
use super::*;
use crate::i18n::label;
use activity::{Change, Phase};

fn search_request(
    tab: SkillCenterTab,
    status: &str,
    search: &str,
    target: Option<&Target>,
) -> Value {
    let mut query = match tab {
        SkillCenterTab::Catalog => catalog_request(status, ""),
        SkillCenterTab::History => {
            let mut request = json!({"operation":"skill.activity.list", "limit":PAGE_SIZE});
            if !status.is_empty() {
                request["status"] = json!(status);
            }
            request
        }
    };
    if let Some(target) = target {
        query["source_id"] = json!(target.source_id);
        query["name"] = json!(target.name);
    } else if !search.trim().is_empty() {
        query["name_contains"] = json!(search.trim());
    }
    query
}

fn when_local(time: chrono::DateTime<chrono::FixedOffset>) -> String {
    time.with_timezone(&chrono::Local)
        .format("%Y-%m-%d %H:%M")
        .to_string()
}

// GPUI truncates soft wraps, but still lays out every explicit newline.
// Only flatten the list preview. Expanded details use the original text.
fn row_preview(value: &str, fallback: &str) -> String {
    let preview = single_line_label(value);
    if preview.is_empty() {
        single_line_label(fallback)
    } else {
        preview
    }
}

fn line(title: &str, source: String, preview: String, theme: Theme) -> Div {
    div()
        .flex_1()
        .min_w_0()
        .overflow_hidden()
        .flex()
        .flex_col()
        .gap(sp(4.0))
        .child(
            div()
                .min_w_0()
                .flex()
                .items_center()
                .gap(px(8.0))
                .child(
                    div()
                        .min_w_0()
                        .truncate()
                        .text_size(sp(14.0))
                        .line_height(sp(20.0))
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(theme.text)
                        .child(single_line_label(title)),
                )
                .child(
                    div()
                        .min_w_0()
                        .truncate()
                        .text_size(sp(11.5))
                        .line_height(sp(16.0))
                        .text_color(theme.text_secondary)
                        .px(px(5.0))
                        .py(px(1.0))
                        .rounded(px(4.0))
                        .bg(theme.inset)
                        .child(single_line_label(&source)),
                ),
        )
        .child(
            div()
                .min_w_0()
                .truncate()
                .text_size(sp(12.5))
                .line_height(sp(18.0))
                .text_color(theme.text_secondary)
                .child(preview),
        )
}

fn details(theme: Theme) -> Div {
    div()
        .w_full()
        .min_w_0()
        .flex_none()
        .flex()
        .flex_col()
        .gap(px(10.0))
        .p(px(14.0))
        .rounded(px(8.0))
        .bg(theme.inset)
}

fn controls() -> Div {
    div().flex().flex_wrap().items_center().gap(px(7.0))
}

fn page_label(title: &'static str, hint: &'static str, theme: Theme) -> Div {
    df_group(theme).child(df_label(title, hint, theme))
}

impl Waku {
    pub(in crate::app::deerflow_settings) fn select_skill_tab(
        &mut self,
        tab: SkillCenterTab,
        target: Option<&Target>,
        cx: &mut Context<Self>,
    ) {
        let state = &mut self.deerflow_settings;
        state.skill_center_tab = tab;
        state.confirm_manage = None;
        state.show_more = false;
        state.skill_browser.activity.detail = None;
        self.settings_scroll.set_offset(gpui::Point::default());
        let name = target.map(|target| target.name.clone()).unwrap_or_default();
        self.skills_search
            .update(cx, |input, cx| input.set_content(name, cx));
        self.deerflow_rebind(cx);
        let state = &mut self.deerflow_settings;
        state.skill_center_loads = [
            search_request(tab, "", "", target),
            json!({"operation":"skill.learning.status"}),
        ]
        .into();
        self.deerflow_flush_skill_center(cx);
        cx.notify();
    }

    pub(in crate::app) fn submit_skill_search(&mut self, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        let query = state.skill_browser.first_page(state.skill_center_tab);
        self.search_skill_list(query["status"].as_str().unwrap_or(""), cx);
    }

    fn search_skill_list(&mut self, status: &str, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        if state.busy() || state.applying() || state.status["running"] != true {
            return;
        }
        let text = self.skills_search.read(cx).content().to_owned();
        let current = state.skill_browser.first_page(state.skill_center_tab);
        let mut query = search_request(state.skill_center_tab, status, &text, None);
        if current["name"].as_str() == Some(text.trim()) && current["source_id"].is_string() {
            query.as_object_mut().unwrap().remove("name_contains");
            query["name"] = current["name"].clone();
            query["source_id"] = current["source_id"].clone();
        }
        self.deerflow_settings.confirm_manage = None;
        self.settings_scroll.set_offset(gpui::Point::default());
        self.deerflow_request("manage", query, cx);
    }

    fn manage_skill_sources(&mut self, cx: &mut Context<Self>) {
        self.deerflow_settings.confirm_manage = None;
        self.open_settings_page(SettingsPage::DeerFlowAdvanced, cx);
        self.deerflow_select_section(Section::Sources, cx);
    }

    pub(in crate::app::deerflow_settings) fn render_deerflow_skill_center(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser;
        let tab = state.skill_center_tab;
        let history = tab == SkillCenterTab::History;
        let busy = state.busy() || state.applying();
        let mut body = div()
            .w_full()
            .min_w_0()
            .flex()
            .flex_col()
            .gap(px(12.0))
            .mt(px(12.0));
        let mut bar = controls().justify_between();
        if state.status["running"] == true
            && let Some(status) = &browser.learning.status
        {
            let (title, hint) = if status.enabled {
                (
                    label("deerflow.skills.on"),
                    label("deerflow.skills.learning_hint"),
                )
            } else {
                (
                    label("deerflow.skills.off"),
                    label("deerflow.skills.off_hint"),
                )
            };
            bar = bar.child(df_label(title, hint, theme));
        }
        bar = bar.child(df_button(
            "df-center-sources",
            label("deerflow.skills.manage_sources"),
            busy,
            false,
            theme,
            cx,
            |this, _, cx| this.manage_skill_sources(cx),
        ));
        body = body.child(bar);
        let mut nav = controls();
        for (value, id, title) in [
            (
                SkillCenterTab::Catalog,
                "df-center-catalog",
                label("deerflow.skills.my_skills"),
            ),
            (
                SkillCenterTab::History,
                "df-center-history",
                label("deerflow.skills.history"),
            ),
        ] {
            nav = nav.child(
                df_button(
                    id,
                    title,
                    busy,
                    SettingsButtonStyle::ModelNavigation {
                        selected: tab == value,
                    },
                    theme,
                    cx,
                    move |this, _, cx| this.select_skill_tab(value, None, cx),
                )
                .h(px(34.0))
                .text_size(sp(14.0))
                .when(tab == value, |el| {
                    el.font_weight(FontWeight::MEDIUM)
                        .border_b_2()
                        .border_color(theme.accent)
                }),
            );
        }
        body = body.child(nav);
        if browser.mutations_pending() && !busy {
            body = body.child(self.render_deerflow_skill_pending(theme, cx));
        }
        if state.status["running"] != true || state.applying() {
            if state.status["running"].is_null() || busy {
                return body.child(label("common.loading_data")).into_any_element();
            }
            return body
                .child(
                    page_label(
                        label("deerflow.skills.offline"),
                        label("deerflow.skills.offline_hint"),
                        theme,
                    )
                    .child(controls().child(df_button(
                        "df-skills-reconnect",
                        label("common.refresh"),
                        false,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.ensure_deerflow_settings(cx),
                    ))),
                )
                .into_any_element();
        }
        let query = browser.first_page(tab);
        let current = query["status"].as_str().unwrap_or("");
        let mut filters = controls();
        let choices: &[(&str, &str)] = if history {
            &[
                ("", label("deerflow.skills.all")),
                ("active", label("deerflow.activity.active")),
                ("published", label("deerflow.skill_center.published")),
                ("unpublished", label("deerflow.activity.unpublished")),
            ]
        } else {
            &[
                ("current", label("deerflow.skills.all")),
                ("enabled", label("deerflow.schedules.enabled")),
                ("disabled", label("deerflow.channels.disabled")),
            ]
        };
        for &(status, title) in choices {
            filters = filters.child(df_button(
                SharedString::from(format!("df-skills-filter-{history}-{status}")),
                title,
                busy,
                status == current,
                theme,
                cx,
                move |this, _, cx| this.search_skill_list(status, cx),
            ));
        }
        let search = controls()
            .child(TextField::new("df-catalog-search", self.skills_search.clone()).w(px(210.0)))
            .child(df_button(
                "df-catalog-search-submit",
                label("deerflow.skills.search"),
                busy,
                false,
                theme,
                cx,
                |this, _, cx| this.submit_skill_search(cx),
            ));
        body = body.child(
            controls()
                .justify_between()
                .child(search)
                .child(filters.child(df_button(
                    "df-skills-refresh",
                    label("common.refresh"),
                    busy,
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.deerflow_queue_skill_center(cx),
                ))),
        );
        let filtered = query["name_contains"].is_string() || query["name"].is_string();
        if filtered {
            let caption = match (query["source_id"].as_str(), query["name"].as_str()) {
                (Some(source), Some(name)) => format!("{source} / {name}"),
                _ => text(&query["name_contains"]),
            };
            body = body.child(
                controls()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(caption)
                    .child(df_button(
                        "df-skills-clear",
                        label("deerflow.skills.clear"),
                        busy,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.select_skill_tab(tab, None, cx),
                    )),
            );
        }
        let loaded = if history {
            browser.activity.items.is_some()
        } else {
            browser.catalog.is_some() && !browser.catalog_stale
        };
        if !loaded {
            if busy || !state.skill_center_loads.is_empty() {
                body = body.child(label("common.loading_data"));
            } else if state.error.is_none() {
                body = body.child(label("deerflow.skills.refresh_hint"));
            }
        } else if history {
            body =
                body.child(self.render_skill_activity(filtered || !current.is_empty(), theme, cx));
        } else {
            body =
                body.child(self.render_skill_catalog(filtered || current != "current", theme, cx));
        }
        let (show, hide) = if history {
            (
                label("deerflow.skills.learning"),
                label("deerflow.skills.hide_learning"),
            )
        } else {
            (
                label("deerflow.skills.chat_feedback"),
                label("deerflow.skills.hide_feedback"),
            )
        };
        if history || state.skills_session_id.is_some() {
            body = body.child(controls().child(df_button(
                "df-center-more",
                if state.show_more { hide } else { show },
                busy,
                state.show_more,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.show_more = !this.deerflow_settings.show_more;
                    if history {
                        if this.deerflow_settings.show_more {
                            this.deerflow_queue_skill_center(cx);
                        } else {
                            this.schedule_activity_refresh(cx);
                        }
                    }
                    cx.notify();
                },
            )));
            if state.show_more {
                if history {
                    body = body
                        .child(self.render_deerflow_learning_overview(theme, cx))
                        .child(self.render_deerflow_generation(theme, cx))
                        .child(self.render_deerflow_discovery(theme, cx))
                        .child(self.render_deerflow_learning(theme, cx));
                } else {
                    body = body
                        .child(self.render_deerflow_feedback(theme, cx))
                        .child(self.render_deerflow_missing(theme, cx));
                }
            }
        }
        body.into_any_element()
    }

    fn render_skill_catalog(
        &self,
        filtered: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser;
        let busy = state.busy() || state.applying();
        let disabled = busy || browser.mutations_pending() || state.dirty || browser.catalog_stale;
        let mut list = df_group(theme).mt(px(0.0)).p(px(12.0)).gap(px(7.0));
        let Some(page) = &browser.catalog else {
            return list.into_any_element();
        };
        if page.skills.is_empty() {
            return self.empty_skill_list(false, filtered, theme, cx);
        }
        for skill in &page.skills {
            let key = format!("{}-{}", skill.target.source_identity, skill.target.name);
            let open = browser
                .selected
                .as_ref()
                .is_some_and(|d| d.skill.target == skill.target);
            let target = skill.target.clone();
            let scope = if skill.builtin {
                label("deerflow.skill_center.builtin")
            } else if skill.target.scope == "workspace" {
                label("deerflow.skills.workspace")
            } else {
                label("deerflow.skills.global")
            };
            let description = row_preview(
                skill.record["description"].as_str().unwrap_or_default(),
                &skill.target.source_id,
            );
            let entry = df_button(
                SharedString::from(format!("df-skill-{key}")),
                line(
                    &skill.target.name,
                    format!("{scope} · {}", skill.target.source_id),
                    description,
                    theme,
                ),
                busy,
                SettingsButtonStyle::ModelNavigation { selected: open },
                theme,
                cx,
                move |this, _, cx| {
                    if open {
                        this.deerflow_settings.skill_browser.selected = None;
                        cx.notify();
                    } else {
                        this.deerflow_request(
                            "manage",
                            json!({"operation":"skill.get","target":target}),
                            cx,
                        );
                    }
                },
            )
            .flex_1()
            .min_w_0()
            .h(sp(60.0))
            .overflow_hidden();
            let observed = skill.clone();
            let status = if skill.head.enabled {
                label("deerflow.schedules.enabled")
            } else {
                label("deerflow.channels.disabled")
            };
            let switch = toggle_switch(
                SharedString::from(format!("df-skill-toggle-{key}")),
                skill.head.enabled,
                disabled,
                theme,
                cx,
                move |this, _, cx| this.deerflow_request("manage", observed.enable_request(), cx),
            );
            list = list.child(
                div()
                    .flex_none()
                    .min_w_0()
                    .flex()
                    .items_center()
                    .gap(px(9.0))
                    .pr(px(8.0))
                    .child(entry)
                    .child(
                        div()
                            .flex_none()
                            .text_size(sp(12.0))
                            .text_color(theme.text_secondary)
                            .child(status),
                    )
                    .child(switch),
            );
            if let Some(detail) = browser
                .selected
                .as_ref()
                .filter(|d| d.skill.target == skill.target)
            {
                list = list.child(self.skill_details(&detail.skill, disabled, theme, cx));
            }
        }
        if browser.catalog_nav.page_number() > 1 || browser.catalog_nav.request(true).is_some() {
            list = list.child(self.render_skill_page_nav(
                "catalog",
                &browser.catalog_nav,
                busy,
                theme,
                cx,
            ));
        }
        div()
            .child(list)
            .child(
                div()
                    .mt(px(10.0))
                    .text_size(sp(12.0))
                    .text_color(theme.text_secondary)
                    .child(label("deerflow.skills.new_tasks")),
            )
            .into_any_element()
    }

    fn skill_details(
        &self,
        skill: &CatalogSkill,
        disabled: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let busy = self.deerflow_settings.busy();
        let mut meta = vec![skill.target.source_id.clone()];
        if !skill.target.workspace.is_empty() {
            meta.push(skill.target.workspace.clone());
        }
        if skill.managed_source {
            meta.push(label("deerflow.skills.managed").into());
        }
        if let Some(time) = skill.timestamp() {
            meta.push(when_local(time));
        }
        let mut group = details(theme).child(df_label(
            meta.join(" · "),
            text(&skill.record["description"]),
            theme,
        ));
        let target = skill.target.clone();
        let mut actions = controls().child(df_button(
            "df-skill-history",
            label("deerflow.skills.view_changes"),
            busy,
            false,
            theme,
            cx,
            move |this, _, cx| this.select_skill_tab(SkillCenterTab::History, Some(&target), cx),
        ));
        if skill.can_refresh_import {
            let request = skill.request("skill.imports.refresh");
            actions = actions.child(df_button(
                "df-skill-source-check",
                label("deerflow.skill_center.check_source"),
                disabled,
                false,
                theme,
                cx,
                move |this, _, cx| this.deerflow_request("manage", request.clone(), cx),
            ));
        }
        if !skill.import_observation.is_null() {
            let status = &skill.import_observation["status"];
            group = group.child(df_label(
                label("deerflow.skill_center.source_check"),
                status_label(status),
                theme,
            ));
            if matches!(status.as_str(), Some("missing" | "unavailable" | "invalid")) {
                actions = actions.child(df_button(
                    "df-skill-source-fix",
                    label("deerflow.skills.manage_sources"),
                    busy,
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.manage_skill_sources(cx),
                ));
            }
        }
        if skill.export["status"] == "failed" {
            group = group.child(df_label(
                label("deerflow.skill_center.sync_failed"),
                label("deerflow.skill_center.retry_export"),
                theme,
            ));
            let observed = skill.clone();
            actions = actions.child(df_button(
                "df-skill-export",
                label("deerflow.skill_center.export_again"),
                disabled,
                false,
                theme,
                cx,
                move |this, _, cx| this.deerflow_request("manage", observed.export_request(), cx),
            ));
        }
        let observed = skill.clone();
        group.child(
            actions.child(
                df_button(
                    "df-skill-delete",
                    label("deerflow.skill_center.delete"),
                    disabled,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings.confirm_manage = Some((
                            tr!(
                                "deerflow.skills.delete_confirm",
                                name = observed.target.name,
                                source = observed.target.source_id
                            ),
                            observed.delete_request(),
                        ));
                        this.settings_scroll.set_offset(gpui::Point::default());
                        cx.notify();
                    },
                )
                .text_color(theme.danger),
            ),
        )
    }

    fn empty_skill_list(
        &self,
        history: bool,
        filtered: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        if filtered {
            let tab = self.deerflow_settings.skill_center_tab;
            return page_label(
                label("deerflow.skills.no_match"),
                label("deerflow.skills.no_match_hint"),
                theme,
            )
            .child(controls().child(df_button(
                "df-skill-all",
                label("deerflow.skills.clear"),
                self.deerflow_settings.busy(),
                false,
                theme,
                cx,
                move |this, _, cx| this.select_skill_tab(tab, None, cx),
            )))
            .into_any_element();
        }
        if history {
            page_label(
                label("deerflow.activity.empty"),
                label("deerflow.activity.empty_hint"),
                theme,
            )
            .into_any_element()
        } else {
            page_label(
                label("deerflow.skills.empty"),
                label("deerflow.skills.empty_hint"),
                theme,
            )
            .into_any_element()
        }
    }

    fn render_skill_activity(
        &self,
        filtered: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.activity;
        let busy = state.busy() || state.applying();
        let mut list = df_group(theme).mt(px(0.0)).p(px(12.0)).gap(px(6.0));
        let Some(rows) = &browser.items else {
            return list.into_any_element();
        };
        if rows.is_empty() {
            return self.empty_skill_list(true, filtered, theme, cx);
        }
        for item in rows {
            let detail = browser
                .detail
                .as_ref()
                .filter(|detail| detail.id == item.id);
            let open = detail.is_some();
            let row = detail.unwrap_or(item);
            let color = match row.phase {
                Phase::Published => theme.success,
                Phase::Rejected | Phase::Failed => theme.warning,
                Phase::Cancelled | Phase::Superseded => theme.text_secondary,
                _ => theme.accent,
            };
            let id = row.id.clone();
            let caption = row_preview(&row.summary, row.outcome());
            list = list.child(
                df_button(
                    SharedString::from(format!("df-change-{id}")),
                    line(
                        &row.target.name,
                        format!("{} · {}", row.action(), row.target.source_id),
                        caption,
                        theme,
                    ),
                    busy,
                    SettingsButtonStyle::ModelNavigation { selected: open },
                    theme,
                    cx,
                    move |this, _, cx| {
                        if open {
                            this.deerflow_settings.skill_browser.activity.detail = None;
                            this.schedule_activity_refresh(cx);
                            cx.notify();
                        } else {
                            this.deerflow_request(
                                "manage",
                                json!({"operation":"skill.activity.get","job_id":id}),
                                cx,
                            );
                        }
                    },
                )
                .w_full()
                .min_w_0()
                .h(sp(60.0))
                .overflow_hidden()
                .gap(px(8.0))
                .child(
                    div()
                        .flex_none()
                        .flex()
                        .flex_col()
                        .items_end()
                        .gap(px(4.0))
                        .child(div().text_color(color).child(row.phase.title()))
                        .child(
                            div()
                                .text_color(theme.text_secondary)
                                .text_size(sp(11.5))
                                .child(when_local(row.updated_at)),
                        ),
                ),
            );
            if let Some(detail) = detail {
                list = list.child(self.activity_details(detail, theme, cx));
            }
        }
        if browser.nav.page_number() > 1 || browser.nav.request(true).is_some() {
            list =
                list.child(self.render_skill_page_nav("activity", &browser.nav, busy, theme, cx));
        }
        list.into_any_element()
    }

    fn activity_details(&self, row: &Change, theme: Theme, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let mut group = details(theme).child(df_label(row.phase.title(), row.outcome(), theme));
        if !row.summary.is_empty() {
            group = group.child(df_label(
                label("deerflow.activity.reason"),
                row.summary.clone(),
                theme,
            ));
        }
        if let Some(verdict) = row.security_result() {
            group = group.child(df_label(
                label("deerflow.skill_center.safety"),
                verdict,
                theme,
            ));
        }
        if !row.diff.is_empty() {
            group = group.child(
                div()
                    .id("df-change-diff")
                    .h(px(220.0))
                    .w_full()
                    .flex_none()
                    .overflow_hidden()
                    .overflow_y_scroll()
                    .p(px(10.0))
                    .rounded(px(6.0))
                    .bg(theme.raised)
                    .text_size(sp(12.5))
                    .line_height(sp(18.0))
                    .child(state.proposal_diff.clone()),
            );
        }
        let mut actions = controls();
        if row.current_exists {
            let target = row.target.clone();
            actions = actions.child(df_button(
                "df-change-current",
                label("deerflow.activity.current"),
                state.busy(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.select_skill_tab(SkillCenterTab::Catalog, Some(&target), cx)
                },
            ));
        }
        if let Some(cancel) = row.cancel() {
            let name = row.target.name.clone();
            actions = actions.child(df_button(
                "df-change-cancel",
                label("deerflow.activity.cancel"),
                state.busy() || state.dirty || state.skill_browser.mutations_pending(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.confirm_manage = Some((
                        tr!("deerflow.activity.cancel_confirm", name = name),
                        cancel.clone(),
                    ));
                    this.settings_scroll.set_offset(gpui::Point::default());
                    cx.notify();
                },
            ));
        }
        group.child(actions)
    }

    // Only refresh the live first page. Never move a selected record, a confirmation
    // or an older cursor out from under someone who is reading it.
    pub(super) fn schedule_activity_refresh(&mut self, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        let list = &state.skill_browser.activity;
        if state.skill_center_tab != SkillCenterTab::History
            || list.nav.page_number() != 1
            || !list
                .items
                .as_ref()
                .is_some_and(|items| items.iter().any(|row| row.phase.group() == "active"))
        {
            return;
        }
        let epoch = list.epoch;
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(Duration::from_secs(8)).await;
            let _ = this.update(cx, |this, cx| {
                let state = &this.deerflow_settings;
                let list = &state.skill_browser.activity;
                if this.settings_page == Some(SettingsPage::DeerFlowSkillCenter)
                    && state.skill_center_tab == SkillCenterTab::History
                    && epoch == list.epoch
                    && list.detail.is_none()
                    && !state.busy()
                    && !state.applying()
                    && !state.show_more
                    && state.confirm_manage.is_none()
                    && !state.skill_browser.mutations_pending()
                    && state.status["running"] == true
                    && state.error.is_none()
                {
                    this.deerflow_request("manage", list.first_page(), cx);
                }
            });
        })
        .detach();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn list_previews_keep_multiline_descriptions_and_summaries_on_one_line() {
        let description = "  整理播客文稿\r\n  生成摘要\n\n\t提取章节  ";
        assert_eq!(
            row_preview(description, "project"),
            "整理播客文稿 生成摘要 提取章节"
        );
        assert_eq!(
            row_preview("first\rsecond\u{2028}third", "done"),
            "first second third"
        );
        assert_eq!(row_preview(" \r\n\t ", "已发布"), "已发布");
        assert_eq!(row_preview("", "project"), "project");
    }

    #[test]
    fn lists_search_with_the_current_filter_and_link_by_exact_source() {
        let mut browser = SkillBrowser::default();
        let query = search_request(SkillCenterTab::History, "unpublished", "  Logs ", None);
        assert_eq!(
            query,
            json!({"operation":"skill.activity.list","status":"unpublished","limit":20,"name_contains":"Logs"})
        );
        browser
            .activity
            .accept(&query, json!({"items":[]}))
            .unwrap();
        let requests = browser.load_requests(SkillCenterTab::History, false, None);
        assert_eq!(requests[0], query);
        assert_eq!(requests.len(), 2);
        let target:Target=serde_json::from_value(json!({"source_id":"work","source_identity":"b".repeat(64),"name":"logs","scope":"global"})).unwrap();
        for tab in [SkillCenterTab::Catalog, SkillCenterTab::History] {
            let linked = search_request(tab, "", "", Some(&target));
            assert_eq!(linked["name"], "logs");
            assert_eq!(linked["source_id"], "work");
            assert!(linked.get("name_contains").is_none());
        }
        assert_eq!(
            search_request(SkillCenterTab::Catalog, "disabled", "Logs", None)["status"],
            "disabled"
        );
    }
}
