//! Team settings have three distinct lifetimes: on-disk state, the page draft and
//! the single open form. Switching rows never writes to disk or mutates live profiles.
use super::*;
use config_file::ProfileDoc;
use gpui::Point;

pub(super) const ROW_HEIGHT: f32 = 66.0;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Status {
    Saved,
    Added,
    Modified,
    Removed,
}

struct Change {
    original_name: Option<String>,
    token: Option<String>,
    removed: bool,
}

#[derive(Default)]
pub(super) struct Draft {
    // Tombstones stay in the document until save, reserving the name for Undo.
    doc: TeamConfigDoc,
    changes: BTreeMap<String, Change>,
}

impl Draft {
    fn new(saved: &TeamConfigDoc) -> Self {
        Self {
            doc: saved.clone(),
            changes: BTreeMap::new(),
        }
    }

    pub(super) fn count(&self) -> usize {
        self.doc.profiles.len()
    }

    pub(super) fn active_count(&self) -> usize {
        self.count() - self.changes.values().filter(|c| c.removed).count()
    }

    pub(super) fn pending(&self) -> usize {
        self.changes.len()
    }

    fn status(&self, name: &str) -> Status {
        match self.changes.get(name) {
            None => Status::Saved,
            Some(c) if c.removed => Status::Removed,
            Some(c) if c.original_name.is_none() => Status::Added,
            Some(_) => Status::Modified,
        }
    }

    fn new_profile(
        &self,
        remote: bool,
        workspace: &Path,
        tokens: &BTreeMap<String, String>,
    ) -> ProfileDoc {
        let prefix = if remote { "worker" } else { "local" };
        let name = (self.count() + 1..)
            .map(|i| format!("{prefix}-{i}"))
            .find(|n| !self.doc.profiles.contains_key(n))
            .unwrap();
        let mut profile = ProfileDoc {
            name,
            ..ProfileDoc::default()
        };
        if remote {
            // Do not make newly added machines overwrite an existing node's token.
            let prefix = profile.name.replace('-', "_").to_ascii_uppercase();
            profile.token_env = (1..)
                .map(|i| {
                    if i == 1 {
                        format!("{prefix}_TOKEN")
                    } else {
                        format!("{prefix}_{i}_TOKEN")
                    }
                })
                .find(|key| {
                    !tokens.contains_key(key)
                        && !self.doc.profiles.values().any(|p| p.token_env == *key)
                })
                .unwrap();
        } else {
            profile.permission = super::turn::DEFAULT_LOCAL_PERMISSION.into();
            profile.workspace = workspace.to_string_lossy().replace('\\', "/");
        }
        profile
    }

    fn token<'a>(&'a self, key: &str, saved: &'a BTreeMap<String, String>) -> Option<&'a str> {
        self.changes
            .iter()
            .find_map(|(name, change)| {
                (!change.removed && self.doc.profiles[name].token_env == key)
                    .then_some(change.token.as_deref())
                    .flatten()
            })
            .or_else(|| saved.get(key).map(String::as_str))
    }

    /// Capture only an explicit credential replacement. A blank field keeps
    /// the saved value, and changing the environment key never copies a secret.
    fn stage(
        &mut self,
        previous: Option<&str>,
        profile: ProfileDoc,
        secret: &str,
        saved: &TeamConfigDoc,
        tokens: &BTreeMap<String, String>,
    ) -> anyhow::Result<()> {
        let mut original = None;
        let mut token = None;
        if let Some(key) = previous {
            let prior = self.doc.profiles.get(key).ok_or_else(|| {
                anyhow::anyhow!(crate::i18n::label("deerflow.team.node_required"))
            })?;
            if self.status(key) == Status::Removed || prior.is_remote() != profile.is_remote() {
                anyhow::bail!(crate::i18n::label("deerflow.team.node_type_locked"));
            }
            original = Some(key.to_owned());
            if let Some(change) = self.changes.get(key) {
                original = change.original_name.clone();
                if prior.token_env == profile.token_env {
                    token = change.token.clone();
                }
            }
        }
        if profile.is_remote() && !secret.is_empty() {
            let env = &profile.token_env;
            if env.is_empty() {
                anyhow::bail!(crate::i18n::label("deerflow.team.token_key_required"));
            }
            if self.changes.iter().any(|(name, c)| {
                Some(name.as_str()) != previous
                    && self.doc.profiles[name].token_env == *env
                    && c.token.as_deref().is_some_and(|v| v != secret)
            }) {
                anyhow::bail!(crate::i18n::label("deerflow.team.token_conflict"));
            }
            token =
                (tokens.get(env).map(String::as_str) != Some(secret)).then(|| secret.to_owned());
        }
        let unchanged = original.as_ref() == Some(&profile.name)
            && saved.profiles.get(&profile.name) == Some(&profile)
            && token.is_none();
        let name = profile.name.clone();
        // put_profile validates first, then moves the original TOML table on
        // rename, preserving unknown keys, comments and the original revision.
        self.doc.put_profile(previous, profile)?;
        if let Some(key) = previous {
            self.changes.remove(key);
        }
        if !unchanged {
            self.changes.insert(
                name,
                Change {
                    original_name: original,
                    token,
                    removed: false,
                },
            );
        }
        Ok(())
    }

    fn remove(&mut self, name: &str) {
        if !self.doc.profiles.contains_key(name) {
            return;
        }
        if self.status(name) == Status::Added {
            self.changes.remove(name);
            self.doc.profiles.remove(name);
        } else {
            self.changes
                .entry(name.to_owned())
                .or_insert_with(|| Change {
                    original_name: Some(name.to_owned()),
                    token: None,
                    removed: false,
                })
                .removed = true;
        }
    }

    fn undo_remove(&mut self, name: &str, saved: &TeamConfigDoc) {
        if let Some(change) = self.changes.get_mut(name) {
            change.removed = false;
            if change.original_name.as_deref() == Some(name)
                && change.token.is_none()
                && saved.profiles.get(name) == self.doc.profiles.get(name)
            {
                self.changes.remove(name);
            }
        }
    }

    pub(super) fn materialize(
        &self,
        original_tokens: &BTreeMap<String, String>,
    ) -> (TeamConfigDoc, BTreeMap<String, String>) {
        let mut doc = self.doc.clone();
        let mut tokens = original_tokens.clone();
        for (name, change) in &self.changes {
            if change.removed {
                doc.profiles.remove(name);
            } else if let Some(value) = &change.token {
                tokens.insert(doc.profiles[name].token_env.clone(), value.clone());
            }
        }
        (doc, tokens)
    }
}

pub(super) struct Row {
    pub name: String,
    pub remote: bool,
    pub location: String,
    pub full_location: String,
    pub permission: String,
    pub status: Status,
}

fn location(profile: &ProfileDoc) -> (String, String) {
    if profile.is_remote() {
        // Keep userinfo, paths, query strings and fragments out of the list.
        let origin = url::Url::parse(profile.remote_url.trim())
            .ok()
            .filter(|url| url.has_host() && matches!(url.scheme(), "https" | "http" | "ws" | "wss"))
            .map(|url| url.origin().ascii_serialization())
            .unwrap_or_else(|| crate::i18n::label("deerflow.team.gateway").to_owned());
        return (origin.clone(), origin);
    }
    let path = profile.workspace.trim();
    if path.is_empty() {
        let label = crate::i18n::label("deerflow.team.default_workspace").to_owned();
        return (label.clone(), label);
    }
    let mut short = path.to_owned();
    if path.chars().count() > 40 {
        let normalized = path.replace('\\', "/");
        let parts: Vec<_> = normalized.split('/').collect();
        if parts.len() > 4 {
            short = format!("{}/…/{}", parts[0], parts[parts.len() - 3..].join("/"));
        }
    }
    (short, path.to_owned())
}

fn rows(draft: &Draft, query: &str) -> Vec<Row> {
    let query = query.trim().to_lowercase();
    draft
        .doc
        .profiles
        .values()
        .filter_map(|profile| {
            let remote = profile.is_remote();
            let (location, full_location) = location(profile);
            if !query.is_empty() {
                let kind = if remote {
                    crate::i18n::label("deerflow.team.gateway")
                } else {
                    crate::i18n::label("deerflow.team.daemon")
                };
                if ![
                    profile.name.as_str(),
                    &profile.description,
                    &full_location,
                    kind,
                ]
                .iter()
                .any(|v| v.to_lowercase().contains(&query))
                {
                    return None;
                }
            }
            Some(Row {
                name: profile.name.clone(),
                remote,
                location,
                full_location,
                permission: profile.permission.clone(),
                status: draft.status(&profile.name),
            })
        })
        .collect()
}

pub(super) struct Form {
    pub previous: Option<String>,
    pub remote: bool,
    pub advanced: bool,
    pub error: Option<String>,
}

pub(super) struct Editor {
    pub draft: Draft,
    pub form: Option<Form>,
    pub confirm: Option<String>,
    pub rows: Vec<Row>,
    pub filter: Entity<TextInput>,
    pub menu: ContextMenuHandle,
    pub list: ListState,
    pub scrollbar: Rc<ScrollbarState>,
    pub cursor: usize,
    pub focus: FocusHandle,
    pub active: usize,
    previous_scroll: Point<Pixels>,
}

impl Editor {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            draft: Draft::default(),
            form: None,
            confirm: None,
            rows: Vec::new(),
            filter: cx.new(|cx| {
                TextInput::new(window, cx)
                    .tab_stop(0)
                    .localized_placeholder("deerflow.team.node_search")
            }),
            menu: ContextMenuHandle::new(cx),
            list: ListState::new(0, ListAlignment::Top, px(ROW_HEIGHT * 2.))
                .with_uniform_item_height(px(ROW_HEIGHT)),
            scrollbar: ScrollbarState::new(),
            cursor: 0,
            focus: cx.focus_handle(),
            active: 0,
            previous_scroll: Point::default(),
        }
    }

    pub(super) fn reset(&mut self, saved: &TeamConfigDoc, cx: &mut App) {
        self.draft = Draft::new(saved);
        self.form = None;
        self.filter.update(cx, |input, cx| input.clear(cx));
        self.cursor = 0;
        self.refresh(cx);
        self.list.scroll_to(ListOffset::default());
    }

    fn refresh(&mut self, cx: &App) {
        self.confirm = None;
        self.rows = rows(&self.draft, self.filter.read(cx).content());
        self.active = self.draft.active_count();
        self.cursor = self.cursor.min(self.rows.len().saturating_sub(1));
        if self.list.item_count() != self.rows.len() {
            self.list
                .reset_with_uniform_height(self.rows.len(), px(ROW_HEIGHT));
        }
    }
}

impl TeamWorkbench {
    pub(in crate::app) fn observe_node_editor(&self, cx: &mut Context<Waku>) {
        cx.subscribe(&self.nodes.filter, |this, _, event: &InputEvent, cx| {
            let tw = &mut this.team_workbench;
            if this.settings_page != Some(SettingsPage::Team)
                || tw.config_editor != ConfigEditor::Ready
                || tw.nodes.form.is_some()
            {
                return;
            }
            match event {
                InputEvent::Edited => {
                    tw.nodes.cursor = 0;
                    tw.nodes.refresh(cx);
                    tw.nodes.list.scroll_to(ListOffset::default());
                    cx.notify();
                }
                InputEvent::Submit(_) if !tw.busy() => {
                    if let Some(row) = tw.nodes.rows.iter().find(|r| r.status != Status::Removed) {
                        let key = row.name.clone();
                        this.open_team_node(Some(key), false, cx);
                    }
                }
                _ => {}
            }
        })
        .detach();
        for input in [
            &self.cfg_mcp_listen,
            &self.cfg_mcp_url,
            &self.cfg_max_active,
            &self.prof_name,
            &self.prof_remote_url,
            &self.prof_token_env,
            &self.prof_mcp_url,
        ] {
            cx.subscribe(input, |this, _, event: &InputEvent, cx| {
                if this.settings_page == Some(SettingsPage::Team)
                    && matches!(event, InputEvent::Edited)
                {
                    cx.notify()
                }
            })
            .detach();
        }
    }

    pub(super) fn token_configured(&self, cx: &App) -> bool {
        let key = self.prof_token_env.read(cx).content().trim();
        !key.is_empty()
            && self
                .nodes
                .draft
                .token(key, &self.config_tokens)
                .is_some_and(|v| !v.is_empty())
    }

    pub(super) fn reset_node_token(&mut self, cx: &mut App) {
        self.token_revealed = false;
        self.prof_token_value.update(cx, |i, cx| {
            i.set_masked(true, cx);
            i.clear(cx)
        });
    }

    pub(super) fn globals_changed(&self, cx: &App) -> bool {
        let saved = &self.config_doc;
        self.cfg_mcp_listen.read(cx).content().trim() != saved.mcp_listen.trim()
            || self.cfg_mcp_url.read(cx).content().trim() != saved.mcp_url.trim()
            || self.cfg_max_active.read(cx).content().trim()
                != saved
                    .max_active
                    .filter(|v| *v != 0)
                    .unwrap_or(4)
                    .to_string()
    }

    fn begin_node(&mut self, previous: Option<String>, new_remote: bool, cx: &mut App) -> bool {
        let draft = &self.nodes.draft;
        let (mut profile, remote) = if let Some(key) = previous.as_deref() {
            let Some(profile) = draft.doc.profiles.get(key) else {
                return false;
            };
            if draft.status(key) == Status::Removed {
                return false;
            }
            (profile.clone(), profile.is_remote())
        } else {
            (
                draft.new_profile(
                    new_remote,
                    &self.paths.default_workspace,
                    &self.config_tokens,
                ),
                new_remote,
            )
        };
        // Match the portable desktop's initial local node. Without a root
        // the coordinator requires explicit bridge and runtime_dir paths.
        if previous.is_none()
            && !remote
            && let Some(root) = &self.paths.portable_root
        {
            profile.desktop_root = root.to_string_lossy().replace('\\', "/");
        }
        let needs_paths = if remote {
            profile.bridge.is_empty() && self.paths.deerflow_acp_bin.is_none()
        } else {
            profile.desktop_root.is_empty()
                && (profile.bridge.is_empty() || profile.runtime_dir.is_empty())
        };
        self.nodes.confirm = None;
        self.nodes.form = Some(Form {
            previous,
            remote,
            advanced: needs_paths,
            error: None,
        });
        self.prof_permission = if profile.permission.trim().is_empty() {
            "ask".into()
        } else {
            profile.permission
        };
        self.reset_node_token(cx);
        for (input, value) in [
            (&self.prof_name, profile.name),
            (&self.prof_desc, profile.description),
            (&self.prof_workspace, profile.workspace),
            (&self.prof_desktop_root, profile.desktop_root),
            (&self.prof_bridge, profile.bridge),
            (&self.prof_remote_url, profile.remote_url),
            (&self.prof_token_env, profile.token_env),
            (&self.prof_mcp_url, profile.mcp_url),
        ] {
            input.update(cx, |i, cx| i.set_content(value, cx));
        }
        true
    }

    fn finish_node(&mut self, apply: bool, cx: &mut App) -> bool {
        if apply {
            match self.stage_node(cx) {
                Ok(name) => {
                    self.notice = None;
                    self.nodes.refresh(cx);
                    if !self.nodes.rows.iter().any(|r| r.name == name) {
                        self.nodes.filter.update(cx, |input, cx| input.clear(cx));
                        self.nodes.refresh(cx);
                    }
                    self.nodes.cursor = self
                        .nodes
                        .rows
                        .iter()
                        .position(|r| r.name == name)
                        .unwrap_or(0);
                }
                Err(e) => {
                    if let Some(form) = &mut self.nodes.form {
                        form.error = Some(e.to_string());
                    }
                    return false;
                }
            }
        }
        self.reset_node_token(cx);
        self.nodes.form = None;
        true
    }

    fn stage_node(&mut self, cx: &App) -> anyhow::Result<String> {
        let Some(form) = self.nodes.form.as_ref() else {
            anyhow::bail!(crate::i18n::label("deerflow.team.node_required"))
        };
        let previous = form.previous.as_deref();
        let mut profile = previous
            .and_then(|key| self.nodes.draft.doc.profiles.get(key))
            .cloned()
            .unwrap_or_default();
        let text = |input: &Entity<TextInput>| input.read(cx).content().trim().to_owned();
        profile.name = text(&self.prof_name);
        profile.description = text(&self.prof_desc);
        profile.permission = self.prof_permission.clone();
        profile.bridge = text(&self.prof_bridge);
        if form.remote {
            profile.configure_remote(
                self.prof_remote_url.read(cx).content(),
                self.paths.deerflow_acp_bin.as_deref(),
            )?;
            profile.token_env = text(&self.prof_token_env);
            profile.mcp_url = text(&self.prof_mcp_url);
        } else {
            profile.workspace = text(&self.prof_workspace);
            profile.desktop_root = text(&self.prof_desktop_root);
            if profile.workspace.is_empty() {
                anyhow::bail!(crate::i18n::label("deerflow.team.workspace_required"));
            }
            if profile.desktop_root.is_empty()
                && (profile.runtime_dir.is_empty() || profile.bridge.is_empty())
            {
                anyhow::bail!(crate::i18n::label("deerflow.team.desktop_required"));
            }
        }
        let name = profile.name.clone();
        self.nodes.draft.stage(
            previous,
            profile,
            self.prof_token_value.read(cx).content(),
            &self.config_doc,
            &self.config_tokens,
        )?;
        Ok(name)
    }
}

impl Waku {
    pub(in crate::app) fn escape_team_nodes(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        let editor = &mut self.team_workbench.nodes;
        if editor.form.is_some() {
            self.close_team_node(false, window, cx);
        } else if editor.confirm.take().is_some() {
            cx.notify();
        } else if !editor.filter.read(cx).content().is_empty() {
            editor.filter.update(cx, |input, cx| input.clear(cx));
        } else {
            return false;
        }
        true
    }

    pub(super) fn open_team_node(
        &mut self,
        previous: Option<String>,
        new_remote: bool,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        if self.settings_page != Some(SettingsPage::Team)
            || tw.config_editor != ConfigEditor::Ready
            || tw.busy()
            || tw.nodes.form.is_some()
        {
            return;
        }
        if !tw.begin_node(previous, new_remote, cx) {
            return;
        }
        tw.nodes.previous_scroll = self.settings_scroll.offset();
        self.settings_scroll.set_offset(Point::default());
        cx.notify();
    }

    pub(super) fn close_team_node(
        &mut self,
        apply: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        if tw.nodes.form.is_none() || tw.config_editor != ConfigEditor::Ready {
            return;
        }
        if !tw.finish_node(apply, cx) {
            cx.notify();
            return;
        }
        self.settings_scroll.set_offset(tw.nodes.previous_scroll);
        if !tw.nodes.rows.is_empty() {
            tw.nodes.list.scroll_to_reveal_item(tw.nodes.cursor);
            if window.last_input_was_keyboard() {
                window.focus(&tw.nodes.focus, cx);
            } else {
                window.focus(&self.settings_focus, cx);
            }
        }
        cx.notify();
    }

    pub(super) fn team_node_action(
        &mut self,
        pos: usize,
        action: RowAction,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        if tw.busy() || tw.config_editor != ConfigEditor::Ready || tw.nodes.form.is_some() {
            return;
        }
        let editor = &mut tw.nodes;
        let Some(row) = editor.rows.get(pos) else {
            return;
        };
        let name = row.name.clone();
        editor.cursor = pos;
        match action {
            RowAction::Edit if row.status != Status::Removed => {
                self.open_team_node(Some(name), false, cx);
                return;
            }
            RowAction::Confirm if row.status != Status::Removed => editor.confirm = Some(name),
            RowAction::Cancel => editor.confirm = None,
            RowAction::Remove if editor.confirm.as_ref() == Some(&name) => {
                editor.draft.remove(&name);
                editor.refresh(cx);
                tw.notice = None;
            }
            RowAction::Undo if row.status == Status::Removed => {
                editor.draft.undo_remove(&name, &tw.config_doc);
                editor.refresh(cx);
            }
            _ => return,
        }
        cx.notify();
    }
}

#[derive(Clone, Copy)]
pub(super) enum RowAction {
    Edit,
    Confirm,
    Remove,
    Cancel,
    Undo,
}

#[cfg(test)]
mod tests {
    use super::*;

    const CONFIG: &str = r#"# user settings
[profiles.desktop]
workspace = "D:/a/long/path/to/the/team/agent-team/workspace"
desktop_root = "D:/DeerFlow"
permission = "full_access"
extra = "keep this" # hand-written
[profiles.gentoo]
description = "Build machine"
remote_url = "https://gentoo.example:8765"
token_env = "GENTOO_TOKEN"
bridge = "D:/Tools/deerflow-acp.exe"
"#;

    #[test]
    fn stage_both_types_rename_and_validate_without_touching_source() {
        let saved = TeamConfigDoc::parse(CONFIG).unwrap();
        let mut draft = Draft::new(&saved);
        let tokens = BTreeMap::from([("GENTOO_TOKEN".into(), "old".into())]);
        let mut local = saved.profiles["desktop"].clone();
        local.name = "build".into();
        local.permission = "deny".into();
        draft
            .stage(Some("desktop"), local, "", &saved, &tokens)
            .unwrap();
        let mut remote = saved.profiles["gentoo"].clone();
        remote.remote_url = "https://builder.example".into();
        draft
            .stage(Some("gentoo"), remote, "new", &saved, &tokens)
            .unwrap();
        assert_eq!(draft.pending(), 2);
        assert_eq!(draft.status("build"), Status::Modified);
        let (doc, candidate) = draft.materialize(&tokens);
        let text = doc.to_toml_string();
        assert!(text.contains("extra = \"keep this\" # hand-written"));
        assert!(!text.contains("new"));
        assert_eq!(doc.original_text(), Some(CONFIG));
        let reloaded = TeamConfigDoc::parse(&text).unwrap();
        assert_eq!(reloaded.profiles["build"].permission, "deny");
        assert_eq!(
            reloaded.profiles["gentoo"].remote_url,
            "https://builder.example"
        );
        assert_eq!(candidate["GENTOO_TOKEN"], "new");
        assert_eq!(tokens["GENTOO_TOKEN"], "old");
        assert_eq!(saved.profiles["desktop"].permission, "full_access");
        assert_eq!(saved.to_toml_string(), CONFIG);
    }

    #[test]
    fn duplicate_or_changed_type_cannot_replace_an_existing_node() {
        let saved = TeamConfigDoc::parse(CONFIG).unwrap();
        let mut draft = Draft::new(&saved);
        let tokens = BTreeMap::new();
        let mut p = saved.profiles["desktop"].clone();
        p.name = "gentoo".into();
        assert!(
            draft
                .stage(Some("desktop"), p, "", &saved, &tokens)
                .is_err()
        );
        let p = saved.profiles["gentoo"].clone();
        assert!(
            draft
                .stage(Some("desktop"), p, "", &saved, &tokens)
                .is_err()
        );
        let mut remote = saved.profiles["gentoo"].clone();
        remote.remote_url.clear();
        assert!(
            draft
                .stage(Some("gentoo"), remote, "", &saved, &tokens)
                .is_err()
        );
        assert_eq!(draft.pending(), 0);
        assert_eq!(draft.doc.to_toml_string(), CONFIG);
    }

    #[test]
    fn removal_and_undo_preserve_other_changes_and_restore_only_live_tokens() {
        let saved = TeamConfigDoc::parse(CONFIG).unwrap();
        let tokens = BTreeMap::from([("GENTOO_TOKEN".into(), "old".into())]);
        let mut draft = Draft::new(&saved);
        let mut p = saved.profiles["desktop"].clone();
        p.permission = "ask".into();
        draft
            .stage(Some("desktop"), p, "", &saved, &tokens)
            .unwrap();
        let remote = saved.profiles["gentoo"].clone();
        draft
            .stage(Some("gentoo"), remote.clone(), "rotated", &saved, &tokens)
            .unwrap();
        draft
            .stage(Some("gentoo"), remote.clone(), "", &saved, &tokens)
            .unwrap();
        draft.remove("gentoo");
        assert_eq!(draft.active_count(), 1);
        assert_eq!(draft.status("gentoo"), Status::Removed);
        let (doc, candidate) = draft.materialize(&tokens);
        assert!(!doc.profiles.contains_key("gentoo"));
        assert_eq!(doc.profiles["desktop"].permission, "ask");
        assert_eq!(candidate, tokens);
        assert!(draft.stage(None, remote, "", &saved, &tokens).is_err());
        draft.undo_remove("gentoo", &saved);
        assert_eq!(draft.status("gentoo"), Status::Modified);
        assert_eq!(draft.materialize(&tokens).1["GENTOO_TOKEN"], "rotated");
        draft
            .stage(
                Some("desktop"),
                saved.profiles["desktop"].clone(),
                "",
                &saved,
                &tokens,
            )
            .unwrap();
        draft.remove("desktop");
        draft.undo_remove("desktop", &saved);
        assert_eq!(draft.status("desktop"), Status::Saved);
        assert_eq!(draft.pending(), 1);
    }

    #[test]
    fn a_new_node_is_discardable_and_an_empty_list_stays_empty() {
        let saved = TeamConfigDoc::parse(CONFIG).unwrap();
        let tokens = BTreeMap::new();
        let mut draft = Draft::new(&saved);
        let mut p = draft.new_profile(true, Path::new("."), &tokens);
        assert_eq!(p.permission, "ask");
        let name = p.name.clone();
        p.configure_remote("https://new.example", Some(Path::new("bridge.exe")))
            .unwrap();
        draft.stage(None, p, "sample", &saved, &tokens).unwrap();
        assert_eq!(draft.status(&name), Status::Added);
        draft.remove(&name);
        assert_eq!(draft.pending(), 0);
        assert_eq!(draft.materialize(&tokens).1, tokens);
        draft.remove("desktop");
        draft.remove("gentoo");
        assert_eq!(draft.active_count(), 0);
        let text = draft.materialize(&tokens).0.to_toml_string();
        assert!(TeamConfigDoc::parse(&text).unwrap().profiles.is_empty());
    }

    #[test]
    fn filter_preserves_identity_and_never_searches_gateway_credentials() {
        let mut saved = TeamConfigDoc::parse(CONFIG).unwrap();
        saved.profiles.get_mut("gentoo").unwrap().remote_url =
            "https://user:pw-secret@gentoo.example:8765/key-hidden?abc#private".into();
        let draft = Draft::new(&saved);
        for query in [" GeNToo ", "BuILD machine", "8765", "Gateway"] {
            let list = rows(&draft, query);
            assert_eq!(list.len(), 1);
            assert_eq!(list[0].name, "gentoo");
            assert_eq!(list[0].location, "https://gentoo.example:8765");
            assert_eq!(list[0].full_location, list[0].location);
        }
        for query in ["pw-secret", "key-hidden", "abc", "private", "GENTOO_TOKEN"] {
            assert!(rows(&draft, query).is_empty());
        }
        assert_eq!(rows(&draft, "a/long/path")[0].name, "desktop");
        assert!(
            rows(&draft, "workspace")[0]
                .location
                .ends_with("agent-team/workspace")
        );
    }

    #[gpui::test]
    fn switching_node_forms_keeps_finished_edits_and_discards_cancelled_fields(
        cx: &mut gpui::TestAppContext,
    ) {
        cx.add_empty_window().update(|window, cx| {
            let mut tw = TeamWorkbench::new(window, cx);
            tw.config_doc = TeamConfigDoc::parse(CONFIG).unwrap();
            tw.config_tokens
                .insert("GENTOO_TOKEN".into(), "saved".into());
            tw.nodes.reset(&tw.config_doc, cx);
            assert_eq!(tw.nodes.rows.len(), 2);
            assert!(tw.begin_node(Some("desktop".into()), true, cx));
            assert!(!tw.nodes.form.as_ref().unwrap().remote);
            tw.prof_name.update(cx, |i, cx| i.set_content("gentoo", cx));
            assert!(!tw.finish_node(true, cx));
            assert!(tw.nodes.form.as_ref().unwrap().error.is_some());
            tw.prof_name
                .update(cx, |i, cx| i.set_content("desktop", cx));
            tw.prof_desc
                .update(cx, |i, cx| i.set_content("updated", cx));
            assert!(tw.finish_node(true, cx));
            assert!(tw.begin_node(Some("gentoo".into()), false, cx));
            assert!(tw.nodes.form.as_ref().unwrap().remote);
            assert!(tw.token_configured(cx));
            assert!(tw.prof_token_value.read(cx).content().is_empty());
            tw.prof_token_value
                .update(cx, |i, cx| i.set_content("unsaved", cx));
            tw.prof_remote_url
                .update(cx, |i, cx| i.set_content("https://cancel.example", cx));
            assert!(tw.finish_node(false, cx));
            assert!(tw.prof_token_value.read(cx).content().is_empty());
            assert_eq!(tw.nodes.draft.pending(), 1);
            assert_eq!(
                tw.nodes.draft.doc.profiles["desktop"].description,
                "updated"
            );
            assert_eq!(
                tw.nodes.draft.doc.profiles["gentoo"],
                tw.config_doc.profiles["gentoo"]
            );
            assert_eq!(
                tw.nodes.draft.materialize(&tw.config_tokens).1,
                tw.config_tokens
            );
            assert!(tw.begin_node(None, true, cx));
            assert!(!tw.finish_node(true, cx));
            assert!(tw.finish_node(false, cx));
            assert_eq!(tw.nodes.draft.pending(), 1);
        });
    }

    #[test]
    fn changing_a_token_key_never_copies_credentials() {
        let saved = TeamConfigDoc::parse(CONFIG).unwrap();
        let tokens = BTreeMap::from([
            ("GENTOO_TOKEN".into(), "previous".into()),
            ("WORKER_3_TOKEN".into(), "other".into()),
        ]);
        let mut draft = Draft::new(&saved);
        let suggested = draft.new_profile(true, Path::new("."), &tokens);
        assert!(!tokens.contains_key(&suggested.token_env));
        let mut p = saved.profiles["gentoo"].clone();
        draft
            .stage(Some("gentoo"), p.clone(), "replacement", &saved, &tokens)
            .unwrap();
        p.token_env = "OTHER_ENV".into();
        draft.stage(Some("gentoo"), p, "", &saved, &tokens).unwrap();
        let (doc, after) = draft.materialize(&tokens);
        assert_eq!(doc.profiles["gentoo"].token_env, "OTHER_ENV");
        assert_eq!(after, tokens);
    }

    #[gpui::test]
    fn new_portable_local_node_is_runnable_without_opening_advanced_settings(
        cx: &mut gpui::TestAppContext,
    ) {
        cx.add_empty_window().update(|window, cx| {
            let mut tw = TeamWorkbench::new(window, cx);
            tw.paths.portable_root = Some(PathBuf::from("D:/DeerFlow"));
            tw.paths.default_workspace =
                PathBuf::from("D:/DeerFlow/user-data/agent-team/workspace");
            tw.nodes.reset(&tw.config_doc, cx);
            assert!(tw.begin_node(None, false, cx));
            assert!(!tw.nodes.form.as_ref().unwrap().advanced);
            assert!(tw.finish_node(true, cx));
            let (doc, _) = tw.nodes.draft.materialize(&BTreeMap::new());
            let local = &doc.profiles["local-1"];
            assert_eq!(local.desktop_root, "D:/DeerFlow");
            assert_eq!(
                local.workspace,
                "D:/DeerFlow/user-data/agent-team/workspace"
            );
            assert_eq!(local.permission, "full_access");
            assert!(!local.is_remote());
            assert!(tw.begin_node(None, true, cx));
            assert_eq!(tw.prof_permission, "ask");
            assert!(tw.prof_desktop_root.read(cx).content().is_empty());
        });
    }

    #[test]
    fn invalid_coordinator_names_and_gateway_addresses_are_rejected_in_the_editor() {
        let saved = TeamConfigDoc::parse(CONFIG).unwrap();
        let mut profile = saved.profiles["gentoo"].clone();
        for name in ["bad name", "-bad", "_bad", "bad/node", &"x".repeat(65)] {
            profile.name = name.into();
            assert!(profile.validate().is_err());
        }
        profile.name = "my.host-1_ok".into();
        assert!(profile.validate().is_ok());
        for url in [
            "ws://example.test",
            "https://user:pass@example.test",
            "https://example.test#part",
            "http://",
            "https://a b",
        ] {
            profile.remote_url = url.into();
            assert!(profile.validate().is_err());
        }
    }
}
