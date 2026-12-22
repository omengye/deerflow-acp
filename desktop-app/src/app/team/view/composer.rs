use super::super::turn::{Audience, policy_name};
use super::super::workspace;
use super::*;
use crate::app::composer::composer_menu_chip;
use crate::i18n::label;
use std::path::Path;

impl Waku {
    pub(super) fn team_turn_controls(
        &self,
        ids: &[String],
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> Div {
        let tw = &self.team_workbench;
        let members = tw.active_members();
        let enabled = !busy && !tw.running() && !members.is_empty();
        let chip = |id: &'static str,
                    image: &'static str,
                    text: String,
                    tooltip: String,
                    items: Vec<MenuItem>,
                    cx: &mut Context<Self>| {
            let handle = self.team_menu_handle(id, cx).with_tab_trigger();
            let trigger = composer_menu_chip(id)
                .debug_selector(move || id.into())
                .icon(image, theme.text_tertiary)
                .label(text)
                .max_w(px(185.))
                .tooltip(Tooltip::text(tooltip))
                .selected(handle.is_open())
                .disabled(!enabled);
            if !enabled {
                return trigger.into_any_element();
            }
            dropdown_menu(
                trigger,
                SharedString::from(format!("{id}-menu")),
                &handle,
                MenuAlign::AboveLeft,
                move |_| items.clone(),
            )
        };

        let preset = tw
            .selected_team()
            .map(|t| t.completion_policy.as_str())
            .unwrap_or("free");
        let direct = ids.len() == 1;
        let mode = if direct {
            label("deerflow.team.mode_direct")
        } else {
            policy_name(tw.turn_policy(ids))
        };
        let mut modes = vec![MenuItem::Header(label("deerflow.team.mode_title").into())];
        let mentions =
            super::super::planner::participants(tw.composer_input.read(cx).content(), &members)
                .unwrap_or_default();
        for free in [false, true] {
            if !free && matches!(preset, "" | "free") {
                continue;
            }
            let weak = cx.entity().downgrade();
            let title = policy_name(if free { "free" } else { preset });
            modes.push(
                MenuItem::new(title, move |_, cx| {
                    let _ = weak.update(cx, |app, cx| {
                        app.team_workbench.setup.free = free;
                        if direct || matches!(app.team_workbench.setup.audience, Audience::One(_)) {
                            app.team_workbench.setup.audience = Audience::All;
                        }
                        app.team_workbench.error = None;
                        cx.notify()
                    });
                })
                .disabled(mentions.len() == 1 || members.len() == 1)
                .selected(!direct && mode == title),
            )
        }
        modes.push(MenuItem::Separator);
        modes.push(MenuItem::Header(label("deerflow.team.mode_direct").into()));
        for m in &members {
            let id = m.id.clone();
            let weak = cx.entity().downgrade();
            modes.push(
                MenuItem::new(m.name.clone(), move |_, cx| {
                    let _ = weak.update(cx, |app, cx| {
                        app.team_workbench.setup.audience = Audience::One(id.clone());
                        app.team_workbench.error = None;
                        cx.notify()
                    });
                })
                .selected(direct && ids[0] == m.id)
                .disabled(mentions.iter().any(|id| id != &m.id)),
            )
        }
        if !mentions.is_empty() || !matches!(tw.setup.audience, Audience::Follow) {
            let weak = cx.entity().downgrade();
            modes.push(MenuItem::Separator);
            modes.push(MenuItem::new(
                label("deerflow.team.follow_mentions"),
                move |_, cx| {
                    let _ = weak.update(cx, |app, cx| {
                        app.team_workbench.setup.audience = Audience::Follow;
                        app.team_workbench.error = None;
                        cx.notify()
                    });
                },
            ));
            if !mentions.is_empty() {
                modes.push(MenuItem::Header(label("deerflow.team.mention_hint").into()));
            }
        }
        let mode_chip = chip(
            "team-mode",
            "icons/users.svg",
            mode.into(),
            label("deerflow.team.mode_title").into(),
            modes,
            cx,
        );

        let approval = div()
            .id("team-approval")
            .debug_selector(|| "team-approval".into())
            .flex()
            .items_center()
            .gap(px(4.))
            .px(px(6.))
            .text_size(sp(12.))
            .text_color(theme.text_secondary)
            .child(tw.approval_label(ids))
            .tooltip(Tooltip::text(label("deerflow.team.approval_hint")))
            .into_any_element();

        let profiles = tw.turn_profiles(ids);
        let title = match profiles.as_slice() {
            [] => label("deerflow.team.workspace_title").to_owned(),
            [p] if p.remote_url.is_empty() => Path::new(&p.workspace)
                .file_name()
                .and_then(|v| v.to_str())
                .unwrap_or(&p.workspace)
                .to_owned(),
            [p] => workspace::location(p),
            _ => label("deerflow.team.multi_workspace").to_owned(),
        };
        let mut folders = vec![MenuItem::Header(
            label("deerflow.team.workspace_title").into(),
        )];
        let mut summary = Vec::new();
        let blocked = workspace::switch_blocked(&tw.serve_state, &tw.work.threads);
        for profile in profiles {
            let location = workspace::location(&profile);
            summary.push(location.clone());
            let remote = !profile.remote_url.is_empty();
            folders.push(MenuItem::Header(profile.name.clone().into()));
            folders.push(
                MenuItem::new(location, |_, _| {})
                    .selected(true)
                    .disabled(true),
            );
            if remote {
                continue;
            }
            let weak = cx.entity().downgrade();
            let p = profile.clone();
            folders.push(
                MenuItem::new(
                    label("deerflow.team.choose_workspace"),
                    move |window, cx| {
                        let _ = weak
                            .update(cx, |app, cx| app.team_pick_workspace(p.clone(), window, cx));
                    },
                )
                .icon("icons/folder-open.svg")
                .disabled(blocked),
            );
            let available = self
                .state
                .projects
                .iter()
                .filter(|p| !p.is_projectless() && p.path.is_absolute())
                .map(|p| (p.display_name(), p.path.clone()));
            let default = (
                label("deerflow.team.default_workspace").to_owned(),
                tw.paths.default_workspace.clone(),
            );
            for (name, path) in std::iter::once(default)
                .chain(available)
                .filter(|(_, p)| p != Path::new(&profile.workspace))
                .take(7)
            {
                let weak = cx.entity().downgrade();
                let p = profile.clone();
                folders.push(
                    MenuItem::new(name, move |window, cx| {
                        let _ = weak.update(cx, |app, cx| {
                            app.team_confirm_workspace(p.clone(), path.clone(), window, cx)
                        });
                    })
                    .icon("icons/folder.svg")
                    .disabled(blocked),
                )
            }
        }
        if blocked {
            folders.push(MenuItem::Header(
                label("deerflow.team.workspace_busy").into(),
            ))
        }
        let tooltip = format!(
            "{}\n{}",
            label("deerflow.team.workspace_title"),
            summary.join("\n")
        );
        let folder_chip = chip(
            "team-workspace",
            "icons/folder.svg",
            title,
            tooltip,
            folders,
            cx,
        );
        composer_controls([mode_chip, approval, folder_chip])
    }
}
