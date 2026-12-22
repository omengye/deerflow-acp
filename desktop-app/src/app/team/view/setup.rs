use super::*;
use crate::i18n::label;

fn choice(selected: bool, text: &str) -> String {
    if selected {
        format!("✓ {text}")
    } else {
        text.to_owned()
    }
}

impl Waku {
    pub(super) fn preset_controls(
        &self,
        editing: bool,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let s = &tw.setup;
        let mut card = div()
            .flex()
            .flex_col()
            .gap(px(7.))
            .text_size(sp(12.))
            .text_color(theme.text_secondary);
        if !s.phase.is_empty() {
            card = card.child(s.phase.clone())
        }
        if editing {
            return card
                .child(df_button(
                    "save-preset",
                    label("deerflow.team.save_preset"),
                    tw.busy(),
                    false,
                    *theme,
                    cx,
                    |this, _, cx| this.team_save_preset(cx),
                ))
                .into_any_element();
        }
        if let Some(p) = &s.pending {
            card = card.child(df_button(
                "continue-preset",
                format!(
                    "{} · {} · {}",
                    label("deerflow.team.resume_preset"),
                    p.draft.name,
                    p.phase()
                ),
                tw.busy(),
                false,
                *theme,
                cx,
                |this, _, cx| this.team_resume_preset(cx),
            ))
        }
        let draft = &s.draft;
        let mut choices = div().flex().flex_wrap().gap(px(5.)).child(df_button(
            "empty-team",
            choice(draft.preset.is_none(), label("deerflow.team.blank")),
            tw.busy(),
            draft.preset.is_none(),
            *theme,
            cx,
            |this, _, cx| this.team_select_preset(None, cx),
        ));
        for preset in super::super::presets::builtins()
            .into_iter()
            .chain(s.library.presets.iter().cloned())
        {
            choices = choices.child(df_button(
                SharedString::from(format!("preset-{}", preset.id)),
                choice(draft.preset.as_ref() == Some(&preset), &preset.name),
                tw.busy(),
                draft.preset.as_ref() == Some(&preset),
                *theme,
                cx,
                move |this, _, cx| this.team_select_preset(Some(preset.clone()), cx),
            ));
        }
        card = card.child(choices);
        if let Some(p) = &draft.preset {
            card = card.child(format!(
                "{} · {}",
                p.completion_policy,
                p.members
                    .iter()
                    .map(|m| format!("{} ({})", m.name, m.role))
                    .collect::<Vec<_>>()
                    .join(" · ")
            ));
            for node in &p.nodes {
                let mut row = div()
                    .flex()
                    .items_center()
                    .flex_wrap()
                    .gap(px(6.))
                    .child(node.key.clone());
                for prof in &tw.profiles {
                    let key = node.key.clone();
                    let name = prof.name.clone();
                    row = row.child(df_button(
                        SharedString::from(format!("map-{key}-{name}")),
                        choice(draft.mapping.get(&key) == Some(&name), &name),
                        tw.busy(),
                        draft.mapping.get(&key) == Some(&name),
                        *theme,
                        cx,
                        move |this, _, cx| {
                            this.team_workbench
                                .setup
                                .draft
                                .mapping
                                .insert(key.clone(), name.clone());
                            cx.notify()
                        },
                    ))
                }
                card = card.child(row)
            }
            card = card.child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(5.))
                    .child(df_button(
                        "own-role",
                        choice(draft.independent, label("deerflow.team.independent")),
                        tw.busy() || draft.materials_only,
                        draft.independent,
                        *theme,
                        cx,
                        |this, _, cx| {
                            let d = &mut this.team_workbench.setup.draft;
                            d.independent = !d.independent;
                            cx.notify()
                        },
                    ))
                    .child(df_button(
                        "skip-role",
                        choice(draft.materials_only, label("deerflow.team.materials")),
                        tw.busy(),
                        draft.materials_only,
                        *theme,
                        cx,
                        |this, _, cx| {
                            let d = &mut this.team_workbench.setup.draft;
                            d.materials_only = !d.materials_only;
                            cx.notify()
                        },
                    )),
            );
            if !draft.materials_only {
                card = card.child(label("deerflow.team.provision"))
            }
        }
        card.into_any_element()
    }

    pub(super) fn member_controls(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let s = &tw.setup;
        let node = &s.capabilities;
        let mut card = div()
            .flex()
            .flex_col()
            .gap(px(7.))
            .text_size(sp(12.))
            .text_color(theme.text_secondary);
        let mut seats = div()
            .flex()
            .items_center()
            .flex_wrap()
            .gap(px(5.))
            .child(label("deerflow.team.seat"));
        for seat in ["lead", "worker", "reviewer"] {
            seats = seats.child(df_button(
                seat,
                choice(
                    s.seat == seat,
                    label(match seat {
                        "lead" => "deerflow.team.lead_label",
                        "worker" => "deerflow.team.seat_worker",
                        _ => "deerflow.team.seat_reviewer",
                    }),
                ),
                tw.busy(),
                s.seat == seat,
                *theme,
                cx,
                move |this, _, cx| {
                    this.team_workbench.setup.seat = seat.into();
                    cx.notify()
                },
            ))
        }
        if s.editing.as_ref().is_some_and(|m| m.seat != "lead")
            && s.seat == "lead"
            && tw.active_members().iter().any(|m| m.seat == "lead")
        {
            seats = seats.child(df_button(
                "replace-lead",
                choice(s.replace_lead, label("deerflow.team.replace_lead")),
                tw.busy(),
                s.replace_lead,
                *theme,
                cx,
                |this, _, cx| {
                    let s = &mut this.team_workbench.setup;
                    s.replace_lead = !s.replace_lead;
                    cx.notify()
                },
            ))
        }
        card = card.child(seats);
        let handle = self
            .team_menu_handle("team-member-role", cx)
            .with_tab_trigger();
        let mut items = Vec::new();
        let mut description = None;
        for item in s.roles() {
            let value = item["value"].as_str().unwrap().to_owned();
            let selected = value == s.role;
            let desc = item["description"].as_str().unwrap_or_default().to_owned();
            if selected && !desc.is_empty() {
                description = Some(desc.clone())
            }
            let weak = cx.entity().downgrade();
            let generation = s.probe_generation;
            items.push(
                MenuItem::new(value.clone(), move |_, cx| {
                    let _ = weak.update(cx, |app, cx| {
                        let tw = &mut app.team_workbench;
                        if tw.busy()
                            || tw.add_member_team_id.is_none()
                            || tw.setup.probe_generation != generation
                        {
                            return;
                        }
                        tw.setup.role = value.clone();
                        if tw.setup.editing.is_none()
                            && tw.modal_member_desc.read(cx).content().is_empty()
                        {
                            tw.modal_member_desc
                                .update(cx, |i, cx| i.set_content(desc.clone(), cx));
                        }
                        tw.modal_error = None;
                        cx.notify()
                    });
                })
                .selected(selected),
            );
        }
        let title = if !s.role.is_empty() {
            s.role.clone()
        } else if s.valid_role() {
            label("deerflow.team.materials").to_owned()
        } else {
            label("deerflow.team.choose_role").to_owned()
        };
        let trigger = div()
            .id("team-member-role-button")
            .debug_selector(|| "team-member-role".into())
            .flex_1()
            .min_w_0()
            .px(px(9.))
            .py(px(6.))
            .rounded(px(6.))
            .border_1()
            .border_color(theme.border_strong)
            .bg(theme.raised)
            .text_color(theme.text)
            .hover(|e| e.bg(theme.overlay))
            .focus_visible(|e| e.border_color(theme.accent))
            .child(format!("{title}  ▾"));
        let picker = if tw.busy() || items.is_empty() {
            trigger.into_any_element()
        } else {
            dropdown_menu(
                trigger,
                "team-member-role-menu",
                &handle,
                MenuAlign::BelowLeft,
                move |_| items.clone(),
            )
        };
        card = card.child(
            div()
                .flex()
                .items_center()
                .gap(px(6.))
                .child(label("deerflow.team.role_binding"))
                .child(picker)
                .child(df_button(
                    "inspect-again",
                    label("deerflow.team.inspect_again"),
                    tw.busy(),
                    false,
                    *theme,
                    cx,
                    |this, _, cx| this.team_probe_member(cx),
                )),
        );
        if let Some(desc) = description {
            card = card.child(div().truncate().child(desc));
        }
        card = card.child(label("deerflow.team.inherit_tools"));
        if let Some(err) = s.probe_error.as_ref() {
            card = card.child(err.clone())
        }
        for (title, field) in [
            ("deerflow.team.slot", &s.slot),
            ("deerflow.team.model_route", &s.model),
            ("deerflow.team.reasoning", &s.effort),
        ] {
            card = card.child(labeled_field(label(title), field.clone(), theme));
        }
        let mut models = div().flex().flex_wrap().gap(px(4.));
        for value in std::iter::once("").chain(
            node["models"]
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(|v| v["value"].as_str()),
        ) {
            let text = if value.is_empty() {
                label("deerflow.team.inherit_choice")
            } else {
                value
            };
            let model = value.to_owned();
            models = models.child(df_button(
                SharedString::from(format!("model-{value}")),
                text.to_owned(),
                tw.busy(),
                s.model.read(cx).content() == value,
                *theme,
                cx,
                move |this, _, cx| {
                    let s = &mut this.team_workbench.setup;
                    s.model.update(cx, |i, cx| i.set_content(model.clone(), cx));
                    s.effort.update(cx, |i, cx| i.clear(cx));
                    cx.notify()
                },
            ));
        }
        card = card.child(models);
        card.into_any_element()
    }
}
