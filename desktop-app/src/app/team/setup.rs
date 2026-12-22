use super::client::MemberInfo;
use super::presets::{Draft, Library, Preset, Progress};
use super::*;
use anyhow::Context as _;
use serde_json::Value;

pub(super) struct Setup {
    pub library: Library,
    pub draft: Draft,
    pub phase: String,
    pub pending: Option<Progress>,
    pub generation: u64,
    pub editing: Option<MemberInfo>,
    pub revision: i64,
    pub role: String,
    pub slot: Entity<TextInput>,
    pub model: Entity<TextInput>,
    pub effort: Entity<TextInput>,
    pub seat: String,
    pub replace_lead: bool,
    pub capabilities: Value,
    pub probe_error: Option<String>,
    pub probe_generation: u64,
    pub free: bool,
    pub audience: turn::Audience,
}

fn input(window: &mut Window, cx: &mut App) -> Entity<TextInput> {
    cx.new(|cx| TextInput::new(window, cx).tab_stop(0))
}

impl Setup {
    pub fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            library: Default::default(),
            draft: Default::default(),
            phase: String::new(),
            pending: None,
            generation: 0,
            editing: None,
            revision: 0,
            role: String::new(),
            slot: input(window, cx),
            model: input(window, cx),
            effort: input(window, cx),
            seat: "worker".into(),
            replace_lead: false,
            capabilities: Value::Null,
            probe_error: None,
            probe_generation: 0,
            free: false,
            audience: Default::default(),
        }
    }
    pub fn roles(&self) -> impl Iterator<Item = &Value> {
        self.capabilities["roles"]
            .as_array()
            .into_iter()
            .flatten()
            .filter(|item| {
                matches!(item["usage"].as_str(), Some("team_only" | "shared"))
                    && item["value"].as_str().is_some_and(|v| !v.is_empty())
                    && item["roleRevision"].as_str().is_some_and(|v| !v.is_empty())
            })
    }
    pub fn valid_role(&self) -> bool {
        if self.role.is_empty() {
            return self
                .editing
                .as_ref()
                .is_some_and(|m| m.role.is_empty() && m.permission == "deny");
        }
        self.roles().any(|role| role["value"] == self.role)
    }
    pub fn clear_run(&mut self) {
        self.free = false;
        self.audience = Default::default();
    }
    pub fn reset_node(&mut self, cx: &mut App) {
        self.role.clear();
        for field in [&self.model, &self.effort] {
            field.update(cx, |i, cx| i.clear(cx))
        }
        self.capabilities = Value::Null;
        self.probe_generation += 1;
    }
}

impl Waku {
    pub(super) fn team_load_presets(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let paths = tw.paths.clone();
        tw.setup.generation += 1;
        let generation = tw.setup.generation;
        tw.setup.phase.clear();
        tw.setup.draft = Draft::default();
        tw.setup.pending = None;
        self.team_read_creation_progress(paths, generation, cx)
    }

    pub(super) fn team_refresh_creation_progress(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        tw.setup.generation += 1;
        let generation = tw.setup.generation;
        let paths = tw.paths.clone();
        self.team_read_creation_progress(paths, generation, cx)
    }

    fn team_read_creation_progress(
        &mut self,
        paths: TeamPaths,
        generation: u64,
        cx: &mut Context<Self>,
    ) {
        cx.spawn(async move |this, cx| {
            let data: anyhow::Result<_> = cx
                .background_executor()
                .spawn(async move {
                    Ok((
                        Library::load(&paths.presets_path())?,
                        Progress::pending(&paths.creation_path())?,
                    ))
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if tw.setup.generation != generation || tw.team_editor.is_none() {
                    return;
                }
                match data {
                    Ok((lib, p)) => {
                        tw.setup.library = lib;
                        tw.setup.pending = p;
                    }
                    Err(e) => tw.modal_error = Some(e.to_string()),
                }
                cx.notify()
            });
        })
        .detach();
    }

    pub(super) fn team_select_preset(&mut self, preset: Option<Preset>, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let mapping = preset
            .as_ref()
            .map(|p| p.mapping(&tw.profiles))
            .unwrap_or_default();
        let name = preset.as_ref().map(|p| p.name.clone()).unwrap_or_default();
        let goal = preset.as_ref().map(|p| p.goal.clone()).unwrap_or_default();
        tw.modal_team_name
            .update(cx, |i, cx| i.set_content(name, cx));
        tw.modal_team_goal
            .update(cx, |i, cx| i.set_content(goal, cx));
        tw.setup.draft = Draft {
            preset,
            mapping,
            ..Default::default()
        };
        tw.modal_error = None;
        tw.team_editor = Some(TeamEditor::Create {
            request_id: format!("waku-{}", Uuid::new_v4()),
        });
        cx.notify()
    }

    pub(super) fn team_resume_preset(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        if let Some(p) = tw.setup.pending.clone() {
            tw.setup.phase = p.phase().to_owned();
            tw.modal_team_name
                .update(cx, |i, cx| i.set_content(p.draft.name.clone(), cx));
            tw.modal_team_goal
                .update(cx, |i, cx| i.set_content(p.draft.goal.clone(), cx));
            tw.setup.draft = p.draft;
            tw.team_editor = Some(TeamEditor::Create {
                request_id: p.request_id,
            });
            tw.modal_error = None;
            cx.notify()
        }
    }

    pub(super) fn team_save_preset(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let Some(team) = tw.selected_team() else {
            return;
        };
        let mut preset = match Preset::export(team, &tw.active_members()) {
            Ok(p) => p,
            Err(e) => {
                tw.modal_error = Some(e.to_string());
                cx.notify();
                return;
            }
        };
        preset.name = tw.modal_team_name.read(cx).content().trim().to_owned();
        preset.goal = tw.modal_team_goal.read(cx).content().trim().to_owned();
        let path = tw.paths.presets_path();
        let revision = tw.setup.library.revision;
        let paths = tw.paths.clone();
        let Some(generation) = tw.requests.begin(false) else {
            return;
        };
        cx.spawn(async move |this, cx| {
            let res: anyhow::Result<_> = cx
                .background_executor()
                .spawn(async move {
                    let cli = TeamCliClient::new(
                        paths.agent_team_bin.context("Missing agent-team")?,
                        paths.config_path,
                        load_tokens(&paths.tokens_path)?,
                    );
                    for n in &preset.nodes {
                        let node = cli.inspect(&n.suggested_profile)?;
                        for m in preset.members.iter_mut().filter(|m| m.node == n.key) {
                            if !m.role.is_empty() {
                                m.role_revision = node["roles"]
                                    .as_array()
                                    .and_then(|v| v.iter().find(|r| r["value"] == m.role))
                                    .and_then(|r| r["roleRevision"].as_str())
                                    .context("Unknown role")?
                                    .into();
                            }
                            if !m.model.is_empty() {
                                m.route_revision = node["models"]
                                    .as_array()
                                    .and_then(|v| v.iter().find(|r| r["value"] == m.model))
                                    .and_then(|r| r["routeRevision"].as_str())
                                    .context("Unknown model route")?
                                    .into();
                            }
                        }
                    }
                    Library::append(&path, revision, preset)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if !tw.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(lib) => {
                        tw.setup.library = lib;
                        tw.modal_error = None;
                        tw.setup.phase =
                            crate::i18n::label("deerflow.team.preset_saved").to_owned();
                    }
                    Err(e) => tw.modal_error = Some(e.to_string()),
                }
                cx.notify()
            });
        })
        .detach();
    }

    pub(super) fn team_edit_member(
        &mut self,
        m: MemberInfo,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.team_open_add_member_modal(Some(m.profile.clone()), window, cx);
        let tw = &mut self.team_workbench;
        if tw.add_member_team_id.as_deref() != Some(&m.team_id) {
            return;
        }
        tw.modal_member_name.update(cx, |i, cx| {
            i.set_content(m.name.clone(), cx);
            i.set_read_only(true)
        });
        tw.modal_member_desc
            .update(cx, |i, cx| i.set_content(m.description.clone(), cx));
        tw.setup.role = m.role.clone();
        for (field, value) in [
            (&tw.setup.slot, &m.slot),
            (&tw.setup.model, &m.model),
            (&tw.setup.effort, &m.reasoning_effort),
        ] {
            field.update(cx, |i, cx| i.set_content(value.clone(), cx))
        }
        tw.setup.seat = m.seat.clone();
        tw.setup.editing = Some(m);
    }

    pub(super) fn team_probe_member(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let Some(profile) = tw.modal_member_profile.clone() else {
            return;
        };
        let paths = tw.paths.clone();
        let Some(identity) = tw.profiles.iter().find(|p| p.name == profile).cloned() else {
            return;
        };
        tw.setup.probe_generation += 1;
        let ticket = tw.setup.probe_generation;
        tw.setup.capabilities = Value::Null;
        tw.setup.probe_error = None;
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<_> = cx
                .background_executor()
                .spawn(async move {
                    let cli = TeamCliClient::new(
                        paths.agent_team_bin.context("Missing agent-team")?,
                        paths.config_path,
                        load_tokens(&paths.tokens_path)?,
                    );
                    cli.inspect(&profile)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if !tw.accepts_probe(ticket, &identity) {
                    return;
                }
                match result {
                    Ok(v) => tw.setup.capabilities = v,
                    Err(e) => tw.setup.probe_error = Some(e.to_string()),
                }
                cx.notify()
            });
        })
        .detach()
    }
}
