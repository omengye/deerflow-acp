//! Portable presets contain choices only. A creation journal holds an immutable
//! request, never a daemon snapshot, secret, prompt, workspace or task grant.
use super::client::{MemberInfo, ProfileInfo, TeamCliClient, TeamInfo};
use super::{TeamPaths, config_save};
use anyhow::{Context as _, Result, bail, ensure};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs,
    path::Path,
};
use uuid::Uuid;

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct Library {
    pub revision: u64,
    pub presets: Vec<Preset>,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct Node {
    pub key: String,
    #[serde(default)]
    pub suggested_profile: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct Choice {
    pub name: String,
    pub node: String,
    pub slot: String,
    pub seat: String,
    #[serde(default)]
    pub role: String,
    #[serde(default)]
    pub model: String,
    #[serde(default)]
    pub reasoning_effort: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub permission: String,
    #[serde(default)]
    pub role_revision: String,
    #[serde(default)]
    pub route_revision: String,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct Preset {
    pub id: String,
    pub name: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub goal: String,
    pub completion_policy: String,
    pub nodes: Vec<Node>,
    pub members: Vec<Choice>,
}

pub(super) fn builtins() -> Vec<Preset> {
    let groups: [(&str, &str, &str, &[(&str, &str, &str, &str)]); 3] = [
        (
            "dev-review",
            "dev",
            "implementation_review",
            &[
                ("architect", "Architect", "lead", "architect"),
                ("developer", "Developer", "worker", "implementer"),
                ("reviewer", "Reviewer", "reviewer", "reviewer"),
            ],
        ),
        (
            "deep-research",
            "research",
            "research_check",
            &[
                ("editor", "EditorLead", "lead", "research-lead"),
                ("researcher", "Researcher", "worker", "researcher"),
                ("writer", "Writer", "worker", "writer"),
                ("fact-checker", "FactChecker", "reviewer", "fact-checker"),
            ],
        ),
        (
            "review-council",
            "panel",
            "two_sides",
            &[
                ("moderator", "Moderator", "lead", "moderator"),
                ("proponent", "Proponent", "worker", "proponent"),
                ("critic", "Critic", "reviewer", "critic"),
            ],
        ),
    ];
    groups
        .into_iter()
        .map(|(id, key, policy, choices)| Preset {
            id: id.into(),
            name: crate::i18n::label(match key {
                "dev" => "deerflow.team.preset_dev",
                "research" => "deerflow.team.preset_research",
                _ => "deerflow.team.preset_panel",
            })
            .to_owned(),
            description: String::new(),
            goal: String::new(),
            completion_policy: policy.into(),
            nodes: vec![Node {
                key: "main".into(),
                suggested_profile: "desktop".into(),
            }],
            members: choices
                .iter()
                .map(|&(slot, name, seat, role)| Choice {
                    node: "main".into(),
                    name: name.into(),
                    slot: slot.into(),
                    seat: seat.into(),
                    role: role.into(),
                    permission: super::turn::DEFAULT_LOCAL_PERMISSION.into(),
                    ..Default::default()
                })
                .collect(),
        })
        .collect()
}

pub(super) fn required(policy: &str) -> Result<&'static [&'static str]> {
    match policy {
        "implementation_review" => Ok(&["developer", "reviewer"]),
        "research_check" => Ok(&["researcher", "writer", "fact-checker"]),
        "two_sides" => Ok(&["proponent", "critic"]),
        "free" => Ok(&[]),
        _ => bail!("Unknown completionPolicy {policy}"),
    }
}

fn portable(s: &str) -> bool {
    !s.starts_with('/')
        && !s.contains(":\\")
        && !s.as_bytes().get(1..3).is_some_and(|s| s == b":/")
        && !s.contains("\\\\")
        && !s.contains('\0')
}

impl Preset {
    fn validate(&self) -> Result<()> {
        ensure!(
            !self.id.trim().is_empty()
                && !self.name.trim().is_empty()
                && (1..=8).contains(&self.members.len()),
            "Invalid preset {}",
            self.id
        );
        let mut nodes = BTreeSet::new();
        for n in &self.nodes {
            ensure!(
                !n.key.trim().is_empty()
                    && nodes.insert(&n.key)
                    && portable(&n.key)
                    && portable(&n.suggested_profile),
                "Invalid node {}",
                n.key
            )
        }
        let mut slots = BTreeSet::new();
        let mut names = BTreeSet::new();
        let mut leads = 0;
        for m in &self.members {
            ensure!(
                nodes.contains(&m.node)
                    && !m.slot.is_empty()
                    && slots.insert(m.slot.as_str())
                    && !m.name.trim().is_empty()
                    && names.insert(m.name.to_lowercase()),
                "Invalid member {}",
                m.name
            );
            ensure!(
                matches!(m.seat.as_str(), "lead" | "worker" | "reviewer")
                    && matches!(m.permission.as_str(), "" | "deny" | "ask" | "allow_always"),
                "Invalid seat or permission"
            );
            ensure!(
                [
                    &m.slot,
                    &m.name,
                    &m.model,
                    &m.reasoning_effort,
                    &m.role,
                    &m.description
                ]
                .iter()
                .all(|s| portable(s)),
                "Nonportable preset field"
            );
            if m.seat == "lead" {
                leads += 1
            }
        }
        ensure!(leads <= 1, "Multiple leads");
        for slot in required(&self.completion_policy)? {
            let m = self
                .members
                .iter()
                .find(|m| m.slot == *slot)
                .with_context(|| format!("Missing {slot}"))?;
            ensure!(
                !m.role.is_empty()
                    && (!matches!(*slot, "reviewer" | "fact-checker") || m.seat == "reviewer"),
                "Unbound {slot}"
            );
        }
        Ok(())
    }

    pub fn export(team: &TeamInfo, members: &[&MemberInfo]) -> Result<Self> {
        let mut nodes: Vec<Node> = vec![];
        let mut choices = vec![];
        for m in members.iter().filter(|m| !m.removed) {
            let key = match nodes.iter().find(|n| n.suggested_profile == m.profile) {
                Some(n) => n.key.clone(),
                None => {
                    let key = format!("node-{}", nodes.len() + 1);
                    nodes.push(Node {
                        key: key.clone(),
                        suggested_profile: m.profile.clone(),
                    });
                    key
                }
            };
            choices.push(Choice {
                name: m.name.clone(),
                node: key,
                slot: if m.slot.is_empty() {
                    format!("member-{}", choices.len() + 1)
                } else {
                    m.slot.clone()
                },
                role: m.role.clone(),
                seat: m.seat.clone(),
                model: m.model.clone(),
                reasoning_effort: m.reasoning_effort.clone(),
                description: m.description.clone(),
                permission: m.permission.clone(),
                ..Default::default()
            });
        }
        let preset = Self {
            id: Uuid::new_v4().to_string(),
            name: team.name.clone(),
            goal: team.goal.clone(),
            description: String::new(),
            completion_policy: team.completion_policy.clone(),
            nodes,
            members: choices,
        };
        preset.validate()?;
        Ok(preset)
    }

    pub fn mapping(&self, profiles: &[ProfileInfo]) -> BTreeMap<String, String> {
        self.nodes
            .iter()
            .map(|n| {
                let matched = profiles
                    .iter()
                    .find(|p| p.name == n.suggested_profile)
                    .or_else(|| {
                        (self.nodes.len() == 1)
                            .then(|| profiles.iter().find(|p| p.remote_url.is_empty()))
                            .flatten()
                    });
                (
                    n.key.clone(),
                    matched.map(|p| p.name.clone()).unwrap_or_default(),
                )
            })
            .collect()
    }
}

fn lock(path: &Path) -> Result<fs::File> {
    fs::create_dir_all(path.parent().context("Missing parent")?)?;
    let f = fs::File::options()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .open(path.with_extension("lock"))?;
    f.try_lock()?;
    Ok(f)
}
fn persist(path: &Path, value: &impl Serialize) -> Result<()> {
    let staged = config_save::stage_file(path, &serde_json::to_string_pretty(value)?)?;
    staged.persist(path).map_err(|e| e.error)?;
    Ok(())
}
fn read<T: serde::de::DeserializeOwned>(path: &Path) -> Result<Option<T>> {
    match fs::read(path) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        data => Ok(Some(
            serde_json::from_slice(&data?)
                .with_context(|| format!("Invalid {}", path.display()))?,
        )),
    }
}
impl Library {
    pub fn load(path: &Path) -> Result<Self> {
        let file: Self = read(path)?.unwrap_or_default();
        let mut ids: BTreeSet<String> = ["dev-review", "deep-research", "review-council"]
            .into_iter()
            .map(String::from)
            .collect();
        for p in &file.presets {
            p.validate()?;
            ensure!(ids.insert(p.id.clone()), "Duplicate preset {}", p.id)
        }
        Ok(file)
    }
    pub fn append(path: &Path, revision: u64, preset: Preset) -> Result<Self> {
        let _lock = lock(path)?;
        let mut file = Self::load(path)?;
        ensure!(file.revision == revision, "revision_conflict");
        preset.validate()?;
        ensure!(
            !matches!(
                preset.id.as_str(),
                "dev-review" | "deep-research" | "review-council"
            ) && !file.presets.iter().any(|p| p.id == preset.id),
            "Duplicate preset"
        );
        file.presets.push(preset);
        file.revision = file.revision.checked_add(1).context("revision overflow")?;
        persist(path, &file)?;
        Ok(file)
    }
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct Draft {
    pub name: String,
    pub goal: String,
    pub preset: Option<Preset>,
    pub mapping: BTreeMap<String, String>,
    pub independent: bool,
    pub materials_only: bool,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct Progress {
    pub request_id: String,
    pub draft: Draft,
    pub roster: Value,
    pub expected: String,
    pub saved: String,
    pub catalog: String,
    pub team: Option<TeamInfo>,
}

fn role_spec(m: &Choice) -> Value {
    let mut tools = vec!["read_file", "ls", "glob", "grep"];
    match m.slot.as_str() {
        "developer" | "writer" => tools.extend(["write_file", "str_replace"]),
        "researcher" | "fact-checker" => tools.extend(["web_search", "web_fetch"]),
        _ => {}
    }
    let duty = match m.slot.as_str() {
        "developer" => {
            "Read before modifying approved files. Report the exact changes and any unrun tests."
        }
        "reviewer" => {
            "Inspect the latest implementation independently. Submit a verdict for the assigned revision."
        }
        "researcher" => {
            "Collect verifiable sources using the permitted network tools. Cite the original URLs."
        }
        "writer" => {
            "Draft a report using the cited sources. Include the exact URLs. Save only when authorized."
        }
        "fact-checker" => {
            "Check the report against original sources. Submit a verdict citing the checked URLs."
        }
        "proponent" => "Argue the supporting side with evidence.",
        "critic" => "Identify risks, objections and counterevidence.",
        "architect" => "Clarify the design, constraints, delivery criteria and risks.",
        "editor" => "Frame the research question and check the editorial brief.",
        _ => "Moderate the discussion and synthesize the independent views.",
    };
    json!({"usage":"team_only","description":duty,"system_prompt":duty,"tools":tools,"skills":[]})
}

fn validate_choice(node: &Value, m: &Choice, role_name: &str) -> Result<()> {
    ensure!(
        !role_name.is_empty(),
        "{} · {}",
        m.name,
        crate::i18n::label("deerflow.team.choose_role")
    );
    {
        let role = node["roles"]
            .as_array()
            .and_then(|v| v.iter().find(|v| v["value"] == role_name))
            .with_context(|| format!("{} · missing role {role_name}", m.name))?;
        ensure!(
            matches!(role["usage"].as_str(), Some("shared" | "team_only"))
                && role["roleRevision"].is_string()
                && (m.role_revision.is_empty() || role["roleRevision"] == m.role_revision),
            "{} · role revision changed",
            m.name
        );
    }
    if !m.model.is_empty() {
        let model = node["models"]
            .as_array()
            .and_then(|v| v.iter().find(|v| v["value"] == m.model))
            .with_context(|| format!("{} · missing model route {}", m.name, m.model))?;
        ensure!(
            m.route_revision.is_empty() || model["routeRevision"] == m.route_revision,
            "Model route changed for {}",
            m.name
        );
        ensure!(
            m.reasoning_effort.is_empty()
                || model["reasoningEfforts"]
                    .as_array()
                    .is_some_and(|v| v.iter().any(|e| e == &m.reasoning_effort)),
            "Unsupported reasoning effort"
        );
    }
    Ok(())
}

impl Progress {
    pub fn pending(path: &Path) -> Result<Option<Self>> {
        Ok(read::<Self>(path)?.filter(|p| p.team.is_none()))
    }
    pub fn phase(&self) -> &'static str {
        if self.team.is_some() {
            "created"
        } else if !self.catalog.is_empty() {
            "applied"
        } else if !self.saved.is_empty() {
            "saved"
        } else {
            "preflight"
        }
    }
}

pub(super) trait PresetHost {
    fn inspect(&self, profile: &str) -> Result<Value>;
    fn create_team(&self, name: &str, goal: &str, id: &str, roster: &Value) -> Result<TeamInfo>;
}

impl PresetHost for TeamCliClient {
    fn inspect(&self, profile: &str) -> Result<Value> {
        TeamCliClient::inspect(self, profile)
    }
    fn create_team(&self, name: &str, goal: &str, id: &str, roster: &Value) -> Result<TeamInfo> {
        TeamCliClient::create_team(self, name, goal, id, roster)
    }
}

pub(super) fn create(
    paths: &TeamPaths,
    cli: &impl PresetHost,
    draft: Draft,
    request_id: String,
    settings_busy: bool,
    mut request: impl FnMut(&str, Value) -> Result<Value>,
) -> Result<TeamInfo> {
    let path = paths.creation_path();
    let _lock = lock(&path)?;
    let last = read::<Progress>(&path)?;
    // A retry of the same draft retains its identity. An edit in the same
    // window is a new operation even when the old response was lost.
    let request_id = match &last {
        Some(prev) if prev.draft != draft && prev.request_id == request_id => {
            format!("waku-{}", Uuid::new_v4())
        }
        _ => request_id,
    };
    let mut p = match last {
        Some(prev)
            if prev.draft == draft && (prev.team.is_none() || prev.request_id == request_id) =>
        {
            prev
        }
        _ => Progress {
            request_id,
            draft,
            roster: Value::Null,
            expected: String::new(),
            saved: String::new(),
            catalog: String::new(),
            team: None,
        },
    };
    if let Some(team) = p.team {
        return Ok(team);
    }
    persist(&path, &p)?;
    // Retry the exact admitted input first. Team create is idempotent even
    // if a member has since changed or a remote node is now unreachable.
    if p.roster.is_null() {
        let mut roster = vec![];
        let mut preset_id = "";
        let mut policy = "free";
        if let Some(preset) = &p.draft.preset {
            preset.validate()?;
            preset_id = &preset.id;
            let builtin = matches!(preset_id, "dev-review" | "deep-research" | "review-council");
            if !p.draft.materials_only {
                policy = &preset.completion_policy
            }
            let mut nodes = BTreeMap::new();
            for node in &preset.nodes {
                let profile = p
                    .draft
                    .mapping
                    .get(&node.key)
                    .filter(|s| !s.is_empty())
                    .with_context(|| format!("Map node {}", node.key))?;
                if !nodes.contains_key(profile) {
                    nodes.insert(profile.clone(), cli.inspect(profile)?);
                }
            }
            let mut status = Value::Null;
            let mut document = Value::Null;
            let mut local = BTreeSet::new();
            let mut changed = false;
            if builtin && !p.draft.materials_only {
                status = request("manage", json!({"operation":"daemon.status"}))?;
                document = request("snapshot", Value::Null)?;
                for (profile, node) in &nodes {
                    if node["nodeId"].is_string() && node["nodeId"] == status["team_node_id"] {
                        local.insert(profile.to_owned());
                    }
                }
            }
            let mut roles = vec![];
            for m in &preset.members {
                let profile = &p.draft.mapping[&m.node];
                let mut role = m.role.clone();
                if p.draft.materials_only {
                    role.clear()
                } else if builtin && local.contains(profile) {
                    let desired = role_spec(m);
                    if p.draft.independent {
                        role = format!("team-{}-{}", preset.id, m.slot)
                    }
                    let roles = &mut document["subagents"]["custom_agents"];
                    let obj = roles.as_object_mut().context("Missing custom_agents")?;
                    if !obj.contains_key(&role) {
                        obj.insert(role.clone(), desired);
                        changed = true;
                    }
                } else {
                    validate_choice(&nodes[profile], m, &role)?;
                }
                roles.push(role);
            }
            let mut reloaded = Value::Null;
            if !local.is_empty() {
                let before = status["config_revision"]
                    .as_str()
                    .context("Missing applied revision")?
                    .to_owned();
                let current = document["config_revision"]
                    .as_str()
                    .context("Missing saved revision")?
                    .to_owned();
                if changed {
                    ensure!(
                        !settings_busy,
                        "{}",
                        crate::i18n::label("deerflow.team.unsaved")
                    );
                    ensure!(before == current, "Unapplied configuration changes");
                    p.expected = before.clone();
                    persist(&path, &p)?;
                    // Do not touch the independently managed MCP sidecar.
                    document
                        .as_object_mut()
                        .unwrap()
                        .remove("client_mcp_servers");
                    document
                        .as_object_mut()
                        .unwrap()
                        .remove("client_mcp_servers_revision");
                    let saved = request("save", document)?;
                    p.saved = saved["config_revision"]
                        .as_str()
                        .context("Missing saved revision")?
                        .to_owned();
                    persist(&path, &p)?;
                } else if before != current {
                    ensure!(
                        p.expected == before && (p.saved.is_empty() || p.saved == current),
                        "revision_conflict"
                    );
                    p.saved = current;
                    persist(&path, &p)?;
                }
                if !p.saved.is_empty() && before != p.saved {
                    ensure!(p.expected == before, "revision_conflict");
                    let envelope = request(
                        "roles.reload",
                        json!({"expectedAppliedRevision":before,"savedRevision":p.saved}),
                    )?;
                    ensure!(
                        envelope["ok"] == true,
                        "{} · {}",
                        crate::i18n::label("deerflow.team.apply_pending"),
                        envelope["error"]
                    );
                    reloaded = envelope["data"].clone();
                    p.catalog = reloaded["catalogRevision"]
                        .as_str()
                        .context("Missing applied catalog")?
                        .to_owned();
                    persist(&path, &p)?;
                }
                for profile in &local {
                    let node = cli.inspect(profile)?;
                    ensure!(
                        node["nodeId"] == status["team_node_id"]
                            && (p.catalog.is_empty() || node["catalogRevision"] == p.catalog),
                        "Catalog changed"
                    );
                    nodes.insert(profile.clone(), node);
                }
            }
            for (m, role) in preset.members.iter().zip(roles) {
                let profile = &p.draft.mapping[&m.node];
                let node = &nodes[profile];
                if !p.draft.materials_only {
                    validate_choice(node, m, &role)?;
                    if local.contains(profile) && !reloaded.is_null() {
                        ensure!(
                            node["roles"]
                                .as_array()
                                .is_some_and(|arr| arr.iter().any(|r| r["value"] == role
                                    && r["roleRevision"] == reloaded["roleRevisions"][&role])),
                            "Role readback mismatch"
                        );
                    }
                    if !m.model.is_empty() && m.route_revision.is_empty() {
                        ensure!(
                            preset
                                .nodes
                                .iter()
                                .any(|n| n.key == m.node && n.suggested_profile == *profile),
                            "{} · select a route on {profile}",
                            m.name
                        )
                    }
                }
                let only = p.draft.materials_only;
                let permission = if only {
                    "deny"
                } else if builtin && m.permission == "allow_always" {
                    super::turn::default_member_permission(node["permission"].as_str())
                } else {
                    &m.permission
                };
                roster.push(json!({"name":m.name,"description":m.description,"slot":m.slot,"seat":m.seat,"profile":profile,"role":role,
                    "permission":permission,"model":if only{""}else{&m.model},"reasoningEffort":if only{""}else{&m.reasoning_effort}}));
            }
        }
        p.roster = json!({"presetId":preset_id,"completionPolicy":policy,"members":roster});
        persist(&path, &p)?;
    }
    let team = cli.create_team(&p.draft.name, &p.draft.goal, &p.request_id, &p.roster)?;
    p.team = Some(team.clone());
    persist(&path, &p)?;
    Ok(team)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::{Cell, RefCell};

    #[test]
    fn presets_require_distinct_seats_and_frozen_slots() {
        for p in builtins() {
            p.validate().unwrap();
            let mut bad = p.clone();
            bad.members[1].seat = "lead".into();
            assert!(bad.validate().is_err());
            bad = p.clone();
            bad.members[1].slot = bad.members[0].slot.clone();
            assert!(bad.validate().is_err());
            bad = p.clone();
            bad.members.pop();
            assert!(bad.validate().is_err());
            bad = p.clone();
            bad.members[0].node = "gone".into();
            assert!(bad.validate().is_err());
        }
    }
    #[test]
    fn export_is_portable_and_conflicts_preserve_bytes() {
        let tmp = tempfile::tempdir().unwrap();
        let path = tmp.path().join("presets.json");
        let team = TeamInfo {
            name: "Delivery".into(),
            completion_policy: "implementation_review".into(),
            ..Default::default()
        };
        let worker = MemberInfo {
            profile: "build".into(),
            name: "dev".into(),
            role: "implementer".into(),
            seat: "worker".into(),
            slot: "developer".into(),
            id: "private-session".into(),
            ..Default::default()
        };
        let reviewer = MemberInfo {
            profile: "check".into(),
            name: "qa".into(),
            role: "reviewer".into(),
            seat: "reviewer".into(),
            slot: "reviewer".into(),
            ..Default::default()
        };
        let gone = MemberInfo {
            removed: true,
            name: "removed".into(),
            ..Default::default()
        };
        let p = Preset::export(&team, &[&worker, &reviewer, &gone]).unwrap();
        assert_eq!(p.nodes.len(), 2);
        assert!(p.mapping(&[]).values().all(String::is_empty));
        let f = Library::append(&path, 0, p.clone()).unwrap();
        assert_eq!(f, Library::load(&path).unwrap());
        let raw = fs::read_to_string(&path).unwrap();
        for denied in [
            "private-session",
            "removed",
            "writeFiles",
            "api_key",
            "system_prompt",
            "workspace",
        ] {
            assert!(!raw.contains(denied))
        }
        assert!(Library::append(&path, 0, p.clone()).is_err());
        assert_eq!(raw, fs::read_to_string(&path).unwrap());
        fs::write(&path, b"bad").unwrap();
        assert!(Library::append(&path, 1, p).is_err());
        assert_eq!(fs::read(&path).unwrap(), b"bad");
    }

    #[derive(Default)]
    struct Host {
        applied: Cell<bool>,
        calls: RefCell<Vec<String>>,
    }
    impl PresetHost for Host {
        fn inspect(&self, _: &str) -> Result<Value> {
            if !self.applied.get() {
                return Ok(json!({"nodeId":"here","catalogRevision":"a","roles":[]}));
            }
            Ok(json!({"nodeId":"here","catalogRevision":"b","roles":[
                {"value":"architect","roleRevision":"1","usage":"team_only"},
                {"value":"implementer","roleRevision":"2","usage":"team_only"},
                {"value":"reviewer","roleRevision":"3","usage":"team_only"}
            ]}))
        }
        fn create_team(&self, name: &str, _: &str, id: &str, roster: &Value) -> Result<TeamInfo> {
            assert_eq!(roster["members"].as_array().unwrap().len(), 3);
            self.calls.borrow_mut().push(id.into());
            if self.calls.borrow().len() == 1 {
                bail!("lost response")
            }
            Ok(TeamInfo {
                id: "one".into(),
                name: name.into(),
                revision: 1,
                ..Default::default()
            })
        }
    }
    #[test]
    fn editing_after_a_lost_response_uses_a_new_request() {
        let tmp = tempfile::tempdir().unwrap();
        let mut paths = TeamPaths::discover();
        paths.data_dir = tmp.path().into();
        let mut draft = Draft {
            name: "first".into(),
            preset: Some(builtins().remove(0)),
            mapping: BTreeMap::from([("main".into(), "remote".into())]),
            materials_only: true,
            ..Default::default()
        };
        let host = Host::default();
        assert!(
            create(
                &paths,
                &host,
                draft.clone(),
                "same".into(),
                false,
                |_, _| panic!("remote config write")
            )
            .is_err()
        );
        draft.name = "new".into();
        create(&paths, &host, draft, "same".into(), false, |_, _| {
            panic!("remote config write")
        })
        .unwrap();
        let ids = host.calls.borrow();
        assert_eq!(ids[0], "same");
        assert_ne!(ids[0], ids[1]);
        let p = read::<Progress>(&paths.creation_path()).unwrap().unwrap();
        assert_eq!(p.roster["completionPolicy"], "free");
        assert!(
            p.roster["members"]
                .as_array()
                .unwrap()
                .iter()
                .all(|m| m["role"] == "" && m["permission"] == "deny")
        );
    }

    #[test]
    fn resume_after_save_apply_and_lost_creation_response() {
        let tmp = tempfile::tempdir().unwrap();
        let mut paths = TeamPaths::discover();
        paths.data_dir = tmp.path().into();
        let draft = Draft {
            name: "Demo".into(),
            preset: Some(builtins().remove(0)),
            mapping: BTreeMap::from([("main".into(), "desktop".into())]),
            ..Default::default()
        };
        let host = Host::default();
        let mut document = json!({"config_revision":"a","subagents":{"custom_agents":{}},"client_mcp_servers":{"private":"secret"}});
        let saves = Cell::new(0);
        let applies = Cell::new(0);
        let mut manage = |op: &str, mut input: Value| -> Result<Value> {
            match op {
                "snapshot" => Ok(document.clone()),
                "manage" => Ok(json!({"team_node_id":"here","config_revision":"a"})),
                "save" => {
                    assert!(input.get("client_mcp_servers").is_none());
                    saves.set(saves.get() + 1);
                    if saves.get() == 1 {
                        bail!("save failed")
                    }
                    input["config_revision"] = json!("b");
                    document = input;
                    Ok(document.clone())
                }
                "roles.reload" => {
                    assert_eq!(
                        input,
                        json!({"expectedAppliedRevision":"a","savedRevision":"b"})
                    );
                    applies.set(applies.get() + 1);
                    if applies.get() == 1 {
                        return Ok(json!({"ok":false,"error":"offline"}));
                    }
                    host.applied.set(true);
                    Ok(
                        json!({"ok":true,"data":{"catalogRevision":"b","roleRevisions":{"architect":"1","implementer":"2","reviewer":"3"}}}),
                    )
                }
                _ => panic!("unexpected {op}"),
            }
        };
        for (id, phase) in [
            ("original", "preflight"),
            ("new1", "saved"),
            ("new2", "applied"),
        ] {
            let err =
                create(&paths, &host, draft.clone(), id.into(), false, &mut manage).unwrap_err();
            let p = Progress::pending(&paths.creation_path()).unwrap().unwrap();
            assert_eq!(p.phase(), phase, "{err}");
            assert_eq!(p.request_id, "original");
            let journal = fs::read_to_string(paths.creation_path()).unwrap();
            assert!(!journal.contains("secret") && !journal.contains("system_prompt"));
        }
        let team = create(&paths, &host, draft, "new3".into(), false, |_, _| {
            panic!("unexpected config write")
        })
        .unwrap();
        assert_eq!(team.id, "one");
        assert_eq!(saves.get(), 2);
        assert_eq!(applies.get(), 2);
        assert_eq!(*host.calls.borrow(), ["original", "original"]);
        assert!(Progress::pending(&paths.creation_path()).unwrap().is_none())
    }
}
