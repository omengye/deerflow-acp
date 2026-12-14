//! Native learning-source view. Render reads only bounded, cached projections.
use super::learning_state::{Pane, Scope};
use super::*;

impl Waku {
    pub(super) fn render_deerflow_learning_overview(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.learning;
        let unavailable = state.busy() || state.applying() || state.status["running"] != true;
        let mut body = df_group(theme)
            .child(df_label(
                crate::i18n::label("deerflow.learning.overview"),
                crate::i18n::label("deerflow.learning.overview_hint"),
                theme,
            ))
            .child(df_button(
                "df-learning-overview-refresh",
                crate::i18n::label("deerflow.learning.refresh_all"),
                unavailable,
                false,
                theme,
                cx,
                |this, _, cx| this.deerflow_queue_skill_center(cx),
            ));
        body = body.child(df_label(
            crate::i18n::label("deerflow.learning.catalog"),
            browser
                .status_summary
                .clone()
                .unwrap_or_else(|| crate::i18n::label("deerflow.learning.loading").into()),
            theme,
        ));
        if let Some(queue) = browser.status.as_ref().and_then(|s| s.queue.as_ref()) {
            body = body.child(df_label(
                crate::i18n::label("deerflow.learning.queue"),
                queue.summary(),
                theme,
            ));
            if !queue.reasons.is_empty() {
                body = body.child(df_label(
                    crate::i18n::label("deerflow.learning.reasons"),
                    queue.reasons_summary(),
                    theme,
                ));
            }
        }
        body = body
            .child(df_label(
                crate::i18n::label("deerflow.learning.discovery"),
                state
                    .skill_browser
                    .discovery
                    .status_summary()
                    .unwrap_or(crate::i18n::label("deerflow.learning.no_discovery"))
                    .to_owned(),
                theme,
            ))
            .child(df_label(
                crate::i18n::label("deerflow.learning.generation"),
                state
                    .skill_browser
                    .generation
                    .status_summary()
                    .unwrap_or_else(|| {
                        crate::i18n::label("deerflow.learning.no_generation").into()
                    }),
                theme,
            ));
        let Some(session) = state
            .skills_session_id
            .as_ref()
            .filter(|session| browser.session_id.as_ref() == Some(*session))
        else {
            return body.into_any_element();
        };
        let query = browser.diagnostics_request();
        body = body
            .child(df_label(
                tr!("deerflow.learning.chat", chat = state.skills_session_title),
                crate::i18n::label("deerflow.learning.diagnostics_hint"),
                theme,
            ))
            .child(df_button(
                "df-learning-diagnostics-refresh",
                crate::i18n::label("deerflow.learning.refresh_chat"),
                unavailable || query.is_none(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if let Some(query) = &query {
                        this.deerflow_request("manage", query.clone(), cx);
                    }
                },
            ));
        let Some(diagnostics) = &browser.diagnostics else {
            return body
                .child(df_label(
                    crate::i18n::label("deerflow.learning.no_diagnostics"),
                    crate::i18n::label("deerflow.learning.diagnostics_help"),
                    theme,
                ))
                .into_any_element();
        };
        body = body.child(df_label(
            crate::i18n::label("deerflow.learning.chat_queue"),
            tr!(
                "deerflow.learning.authorization",
                version = diagnostics.consent_epoch,
                worker = if diagnostics.running {
                    crate::i18n::label("deerflow.auto_patch.running")
                } else {
                    crate::i18n::label("deerflow.learning.offline")
                },
                summary = diagnostics.queue.summary()
            ),
            theme,
        ));
        if !diagnostics.queue.reasons.is_empty() {
            body = body.child(df_label(
                crate::i18n::label("deerflow.learning.chat_reasons"),
                diagnostics.queue.reasons_summary(),
                theme,
            ));
        }
        if diagnostics.inputs.is_empty() && diagnostics.jobs.is_empty() {
            body = body.child(df_label(
                crate::i18n::label("deerflow.learning.empty"),
                crate::i18n::label("deerflow.learning.capture_hint"),
                theme,
            ));
        }
        let visible = if browser.diagnostics_expanded {
            super::learning_diagnostics::LIMIT
        } else {
            3
        };
        if diagnostics.inputs.len() > 3
            || diagnostics
                .jobs
                .iter()
                .filter(|job| job.job.state == "failed")
                .count()
                > 3
        {
            body = body.child(df_button(
                "df-learning-diagnostics-details",
                if browser.diagnostics_expanded {
                    crate::i18n::label("deerflow.learning.collapse")
                } else {
                    crate::i18n::label("deerflow.learning.expand")
                },
                false,
                browser.diagnostics_expanded,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_settings
                        .skill_browser
                        .learning
                        .diagnostics_expanded = !this
                        .deerflow_settings
                        .skill_browser
                        .learning
                        .diagnostics_expanded;
                    cx.notify();
                },
            ));
        }
        for (index, input) in diagnostics.inputs.iter().take(visible).enumerate() {
            body = body.child(df_label(
                tr!("deerflow.learning.input", id = index + 1),
                input.summary(),
                theme,
            ));
            if matches!(
                input.reason.as_str(),
                "tree_unsettled" | "source_active" | "unsafe_outcome"
            ) || input.state == "awaiting_completion"
            {
                let native_session = session.clone();
                let run_id = input.run_id.clone();
                body = body.child(df_button(
                    SharedString::from(format!("df-learning-task-{index}")),
                    crate::i18n::label("deerflow.learning.original"),
                    unavailable,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.open_deerflow_learning_recovery(
                            &native_session,
                            Some(&run_id),
                            false,
                            cx,
                        )
                    },
                ));
                let native_session = session.clone();
                let run_id = input.run_id.clone();
                body = body.child(df_button(
                    SharedString::from(format!("df-learning-receipt-{index}")),
                    crate::i18n::label("deerflow.learning.uncertain"),
                    unavailable,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.open_deerflow_learning_recovery(
                            &native_session,
                            Some(&run_id),
                            true,
                            cx,
                        )
                    },
                ));
            }
        }
        for (index, item) in diagnostics
            .jobs
            .iter()
            .filter(|item| item.job.state == "failed")
            .take(visible)
            .enumerate()
        {
            let request = browser.extraction_retry_request(&item.job.id);
            body = body.child(df_label(
                tr!("deerflow.learning.failed_job", id = item.job.id),
                tr!(
                    "deerflow.learning.failure_detail",
                    kind = item.job.kind,
                    code = item.job.error_code,
                    version = item.job.state_version,
                    details = if item.retryable {
                        crate::i18n::label("deerflow.learning.retry_hint").to_owned()
                    } else {
                        super::learning_diagnostics::reason(&item.retry_reason)
                    }
                ),
                theme,
            ));
            if item.retryable {
                body = body.child(df_button(
                    SharedString::from(format!("df-learning-extraction-retry-{index}")),
                    crate::i18n::label("deerflow.learning.retry"),
                    unavailable || state.skill_browser.mutations_pending() || request.is_none(),
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        if let Some(request) = &request {
                            this.deerflow_settings.confirm_manage = Some((
                                crate::i18n::label("deerflow.learning.retry_warning").into(),
                                request.clone(),
                            ));
                            cx.notify();
                        }
                    }));
            }
        }
        if diagnostics.truncated {
            body = body.child(df_label(
                crate::i18n::label("deerflow.learning.truncated"),
                crate::i18n::label("deerflow.learning.truncated_hint"),
                theme,
            ));
        }
        body.into_any_element()
    }

    pub(super) fn render_deerflow_learning(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.learning;
        let supported = true;
        let unavailable =
            !supported || state.busy() || state.applying() || state.status["running"] != true;
        let mutation_disabled = unavailable || state.skill_browser.mutations_pending();
        let mut body = div().child(df_group(theme).child(df_label(
            crate::i18n::label("deerflow.learning.sources"),
            crate::i18n::label("deerflow.learning.sources_hint"),
            theme,
        )));
        if !supported {
            return body
                .child(df_label(
                    crate::i18n::label("deerflow.learning.unsupported"),
                    crate::i18n::label("deerflow.learning.upgrade"),
                    theme,
                ))
                .into_any_element();
        }
        let mut status = df_group(theme).child(df_button(
            "df-learning-status",
            crate::i18n::label("deerflow.learning.refresh"),
            unavailable,
            false,
            theme,
            cx,
            |this, _, cx| {
                this.deerflow_request("manage", json!({"operation":"skill.learning.status"}), cx)
            },
        ));
        if let Some(summary) = &browser.status_summary {
            status = status.child(df_label(
                crate::i18n::label("deerflow.learning.host"),
                summary.clone(),
                theme,
            ));
        } else {
            status = status.child(df_label(
                crate::i18n::label("deerflow.learning.no_status"),
                crate::i18n::label("deerflow.learning.service_hint"),
                theme,
            ));
        }
        body = body.child(status);
        let Some(session) = state
            .skills_session_id
            .as_ref()
            .filter(|s| browser.session_id.as_ref() == Some(*s))
        else {
            return body.into_any_element();
        };
        let mut controls = df_group(theme)
            .child(df_label(
                tr!(
                    "deerflow.learning.source_chat",
                    name = state.skills_session_title
                ),
                tr!("deerflow.learning.native", session = session),
                theme,
            ))
            .child(df_button(
                "df-learning-control-refresh",
                crate::i18n::label("deerflow.learning.refresh_sharing"),
                unavailable,
                false,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_sync_missing_session(cx);
                    if let Some(session) = this.deerflow_settings.skills_session_id.clone() {
                        this.deerflow_request(
                            "manage",
                            json!({"operation":"skill.learning.control.get", "session_id":session}),
                            cx,
                        );
                    }
                },
            ));
        if let Some(control) = &browser.control {
            let (shared_status, sharing_label, explanation) = if control.workspace_shared {
                (
                    crate::i18n::label("deerflow.learning.enabled"),
                    crate::i18n::label("deerflow.learning.revoke"),
                    crate::i18n::label("deerflow.learning.revoke_warning"),
                )
            } else {
                (
                    crate::i18n::label("deerflow.learning.disabled"),
                    crate::i18n::label("deerflow.learning.share"),
                    crate::i18n::label("deerflow.learning.share_warning"),
                )
            };
            controls = controls.child(df_label(
                crate::i18n::label("deerflow.learning.sharing"),
                shared_status,
                theme,
            ));
            let sharing = browser.sharing_request(!control.workspace_shared);
            let mut actions = div().flex().flex_wrap().gap(px(6.0)).child(df_button(
                "df-learning-sharing",
                sharing_label,
                mutation_disabled || sharing.is_none(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if let Some(request) = &sharing {
                        this.deerflow_settings.confirm_manage =
                            Some((explanation.to_owned(), request.clone()));
                        cx.notify();
                    }
                },
            ));
            let episode = browser.episode_request();
            actions = actions.child(df_button(
                "df-learning-episode",
                crate::i18n::label("deerflow.learning.new_goal"),
                mutation_disabled || episode.is_none(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if let Some(request) = &episode {
                        this.deerflow_settings.confirm_manage = Some((
                            crate::i18n::label("deerflow.learning.goal_warning").into(),
                            request.clone(),
                        ));
                        cx.notify();
                    }
                }));
            controls = controls.child(actions);
            if !browser
                .status
                .as_ref()
                .is_some_and(|s| s.cross_session_enabled)
            {
                controls = controls.child(df_label(
                    crate::i18n::label("deerflow.learning.sharing_unavailable"),
                    crate::i18n::label("deerflow.learning.sharing_required"),
                    theme,
                ));
            }
        } else {
            controls = controls.child(df_label(
                crate::i18n::label("deerflow.learning.sharing_stale"),
                crate::i18n::label("deerflow.learning.sharing_hint"),
                theme,
            ));
        }
        if let Some(result) = &browser.last_result {
            controls = controls.child(df_label(
                crate::i18n::label("deerflow.learning.receipt"),
                result.clone(),
                theme,
            ));
        }
        body = body.child(controls);

        let mut history = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.learning.history"),
            crate::i18n::label("deerflow.learning.history_hint"),
            theme,
        ));
        let mut panes = div().flex().flex_wrap().gap(px(6.0));
        for pane in [Pane::Experiences, Pane::Patterns, Pane::Matches, Pane::Jobs] {
            panes = panes.child(df_button(
                SharedString::from(format!("df-learning-pane-{pane:?}")),
                pane.label(),
                state.busy(),
                browser.pane == pane,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings
                        .skill_browser
                        .learning
                        .choose_pane(pane);
                    this.deerflow_settings.confirm_manage = None;
                    cx.notify();
                },
            ));
        }
        history = history.child(panes);
        if browser.pane.supports_workspace() {
            let mut scopes = div().flex().flex_wrap().gap(px(6.0));
            for (scope, caption) in [
                (
                    Scope::Session,
                    crate::i18n::label("deerflow.learning.private"),
                ),
                (
                    Scope::Workspace,
                    crate::i18n::label("deerflow.learning.shared"),
                ),
            ] {
                scopes = scopes.child(df_button(
                    SharedString::from(format!("df-learning-scope-{scope:?}")),
                    caption,
                    state.busy() || scope == Scope::Workspace && !browser.workspace_available(),
                    browser.scope == scope,
                    theme,
                    cx,
                    move |this, _, cx| {
                        if this
                            .deerflow_settings
                            .skill_browser
                            .learning
                            .choose_scope(scope)
                        {
                            this.deerflow_settings.confirm_manage = None;
                            cx.notify();
                        }
                    },
                ));
            }
            history = history.child(scopes).child(df_label(
                crate::i18n::label("deerflow.learning.boundary"),
                crate::i18n::label("deerflow.learning.boundary_hint"),
                theme,
            ));
        }
        let query = browser.page_request();
        history = history.child(df_button(
            "df-learning-history-refresh",
            tr!(
                "deerflow.learning.refresh_tab",
                section = browser.pane.label()
            ),
            unavailable || query.is_none(),
            false,
            theme,
            cx,
            move |this, _, cx| {
                if let Some(query) = &query {
                    this.deerflow_request("manage", query.clone(), cx);
                }
            },
        ));
        if browser.loaded && browser.rows.is_empty() {
            history = history.child(df_label(
                crate::i18n::label("deerflow.learning.empty_scope"),
                crate::i18n::label("deerflow.learning.empty_hint"),
                theme,
            ));
        }
        for row in &browser.rows {
            let id = row.id.clone();
            history = history.child(
                df_button(
                    SharedString::from(format!("df-learning-row-{id}")),
                    row.title.clone(),
                    state.busy(),
                    browser.selected.as_ref() == Some(&id),
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings
                            .skill_browser
                            .learning
                            .select_row(&id);
                        this.deerflow_settings.confirm_manage = None;
                        cx.notify();
                    },
                )
                .w_full()
                .min_w_0()
                .justify_start()
                .overflow_hidden(),
            );
        }
        history = history.child(self.render_skill_page_nav(
            "learning",
            &browser.nav,
            unavailable || !browser.loaded,
            theme,
            cx,
        ));
        if let Some(row) = browser
            .rows
            .iter()
            .find(|row| browser.selected.as_ref() == Some(&row.id))
        {
            history = history
                .child(df_label(row.title.clone(), row.detail.clone(), theme).whitespace_normal());
            if !browser.source_members().is_empty() {
                history = history.child(df_label(
                    crate::i18n::label("deerflow.learning.redacted"),
                    crate::i18n::label("deerflow.learning.redacted_hint"),
                    theme,
                ));
                let mut members = div().flex().flex_wrap().gap(px(6.0));
                for (i, member) in browser.source_members().iter().enumerate() {
                    let request = browser.source_request(member);
                    members = members.child(df_button(
                        SharedString::from(format!("df-learning-source-{member}")),
                        tr!("deerflow.learning.member_source", member = i + 1),
                        unavailable || request.is_none(),
                        browser.source_selected(member),
                        theme,
                        cx,
                        move |this, _, cx| {
                            if let Some(request) = &request {
                                this.deerflow_request("manage", request.clone(), cx);
                            }
                        },
                    ));
                }
                history = history.child(members);
                if let Some(detail) = browser.source_detail() {
                    history = history.child(
                        df_label(
                            crate::i18n::label("deerflow.learning.cached"),
                            detail.to_owned(),
                            theme,
                        )
                        .whitespace_normal(),
                    );
                }
            }
            if let Some(request) = browser.ignore_request() {
                let ignored = request["review"]["ignored"] == true;
                history = history.child(df_button(
                    "df-learning-pattern-ignore",
                    if ignored {
                        crate::i18n::label("deerflow.learning.ignore")
                    } else {
                        crate::i18n::label("deerflow.learning.restore")
                    },
                    mutation_disabled,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        if ignored {
                            this.deerflow_settings.confirm_manage = Some((
                                crate::i18n::label("deerflow.learning.ignore_warning").into(),
                                request.clone(),
                            ));
                            cx.notify();
                        } else {
                            this.deerflow_settings.confirm_manage = None;
                            this.deerflow_request("manage", request.clone(), cx);
                        }
                    }));
            }
            if browser.pane == Pane::Patterns {
                history = history.child(df_label(crate::i18n::label("deerflow.learning.manual_retry"),
                    crate::i18n::label("deerflow.learning.manual_hint"), theme))
                    .child(df_button("df-learning-choose-retry", crate::i18n::label("deerflow.learning.refresh_original"), unavailable, false, theme, cx,
                        |this, _, cx| {
                            this.deerflow_settings.skill_center_tab = presentation::SkillCenterTab::History;
                            this.deerflow_settings.show_more = true;
                            this.deerflow_settings.confirm_manage = None;
                            this.deerflow_request("manage", json!({"operation":"skill.generation.list", "limit":skills::PAGE_SIZE}), cx);
                        }));
                if let Some((previous, caption)) =
                    state.skill_browser.generation.creation_retry_previous()
                {
                    history = history.child(df_label(
                        crate::i18n::label("deerflow.learning.check_original"),
                        caption,
                        theme,
                    ));
                    let request = browser.creation_retry_prepare_request(&previous);
                    history = history.child(df_button(
                        "df-learning-retry-prepare",
                        crate::i18n::label("deerflow.learning.check_eligibility"),
                        unavailable || mutation_disabled || request.is_none(),
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            if let Some(request) = &request {
                                this.deerflow_request("manage", request.clone(), cx);
                            }
                        },
                    ));
                }
                if let Some(caption) = browser.creation_retry_caption() {
                    history = history.child(df_label(
                        crate::i18n::label("deerflow.learning.eligible"),
                        caption,
                        theme,
                    ));
                    let request = browser.creation_retry_request();
                    let allowed = request
                        .as_ref()
                        .is_some_and(|request| state.skill_browser.can_begin(request));
                    history = history.child(df_button(
                        "df-learning-retry-enqueue",
                        crate::i18n::label("deerflow.learning.authorize"),
                        mutation_disabled || !allowed,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            if let Some(request) = &request {
                                this.deerflow_settings.confirm_manage = None;
                                this.deerflow_request("manage", request.clone(), cx);
                            }
                        },
                    ));
                }
                history = history
                    .child(df_label(
                        crate::i18n::label("deerflow.learning.adjudicate"),
                        crate::i18n::label("deerflow.learning.adjudicate_hint"),
                        theme,
                    ))
                    .child(df_button(
                        "df-learning-choose-target",
                        crate::i18n::label("deerflow.learning.select_target"),
                        unavailable,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.skill_center_tab = presentation::SkillCenterTab::Catalog;
                            this.deerflow_settings.confirm_manage = None;
                            this.deerflow_request("manage", json!({"operation":"skill.list", "limit":skills::PAGE_SIZE}), cx);
                        }));
                if let Some(caption) = state.skill_browser.learning_target_caption() {
                    history = history.child(df_label(
                        crate::i18n::label("deerflow.learning.cached_target"),
                        caption,
                        theme,
                    ));
                    let mut actions = div().flex().flex_wrap().gap(px(6.0));
                    for (relation, label) in [
                        ("body_gap", crate::i18n::label("deerflow.learning.body_gap")),
                        (
                            "trigger_mismatch",
                            crate::i18n::label("deerflow.learning.trigger_mismatch"),
                        ),
                        (
                            "already_covered",
                            crate::i18n::label("deerflow.learning.covered"),
                        ),
                    ] {
                        let request = state.skill_browser.learning_adjudication_request(relation);
                        actions = actions.child(df_button(SharedString::from(format!("df-learning-adjudicate-{relation}")), label,
                            mutation_disabled || request.is_none(), false, theme, cx, move |this, _, cx| {
                                if let Some(request) = &request {
                                    this.deerflow_settings.confirm_manage = Some((
                                        crate::i18n::label("deerflow.learning.correct_hint").into(),
                                        request.clone(),
                                    ));
                                    cx.notify();
                                }
                            }));
                    }
                    history = history.child(actions);
                } else {
                    history = history.child(df_label(
                        crate::i18n::label("deerflow.learning.no_target"),
                        crate::i18n::label("deerflow.learning.choose_target"),
                        theme,
                    ));
                }
            }
            if let Some(request) = &row.cancel {
                let request = request.clone();
                history = history.child(df_button(
                    "df-learning-job-cancel",
                    crate::i18n::label("deerflow.learning.cancel"),
                    mutation_disabled,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings.confirm_manage = None;
                        this.deerflow_request("manage", request.clone(), cx);
                    },
                ));
                history = history.child(df_label(
                    crate::i18n::label("deerflow.generation.cancel_title"),
                    crate::i18n::label("deerflow.learning.cancel_hint"),
                    theme,
                ));
            }
        }
        body = body.child(history).child(df_group(theme).child(df_label(crate::i18n::label("deerflow.learning.adoption"),
            crate::i18n::label("deerflow.learning.adoption_hint"), theme))
            .child(div().flex().flex_wrap().gap(px(6.0))
                .child(df_button("df-learning-discovery", crate::i18n::label("deerflow.learning.view_sources"), unavailable, false, theme, cx, |this, _, cx| {
                    this.deerflow_settings.skill_center_tab = presentation::SkillCenterTab::History;
                    this.deerflow_settings.show_more = true;
                    this.deerflow_settings.confirm_manage = None;
                    this.deerflow_request("manage", json!({"operation":"skill.discovery.list", "limit":skills::PAGE_SIZE}), cx);
                }))
                .child(df_button("df-learning-review", crate::i18n::label("deerflow.learning.view_candidates"), unavailable, false, theme, cx, |this, _, cx| {
                    this.deerflow_settings.skill_center_tab = presentation::SkillCenterTab::Review;
                    this.deerflow_settings.show_more = true;
                    this.deerflow_settings.confirm_manage = None;
                    this.deerflow_request("manage", json!({"operation":"proposal.list", "limit":skills::PAGE_SIZE}), cx);
                }))));
        body.into_any_element()
    }
}
