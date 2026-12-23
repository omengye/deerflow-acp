//! Executed by TestNativeDesktopWorkflow with an isolated loopback model,
//! coordinator and profile. Never use the user's running desktop configuration.
use super::TeamPaths;
use super::client::{Collaboration, TeamCliClient};
use super::presets::{self, Draft};
use anyhow::{Context as _, Result, bail, ensure};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use std::io::Write;
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

fn fixture_command(root: &std::path::Path, op: &str, mut input: Value) -> Result<Value> {
    let mut command = match op {
        "snapshot" | "save" => {
            let mut c = Command::new(std::env::var("DEERFLOW_TEST_CONFIG")?);
            c.arg("--config")
                .arg(root.join("config.yaml"))
                .arg("--user-data")
                .arg(root.join("profile"))
                .arg("--resources")
                .arg(root.join("resources"))
                .arg(op);
            c
        }
        "manage" | "roles.reload" => {
            if op == "roles.reload" {
                input["operation"] = json!(op)
            }
            let mut c = Command::new(std::env::var("DEERFLOW_TEST_BRIDGE")?);
            c.arg("--manage")
                .arg("--config")
                .arg(root.join("config.yaml"))
                .arg("--runtime-dir")
                .arg(root.join("runtime"))
                .arg("--daemon")
                .arg(std::env::var("DEERFLOW_TEST_GO_DAEMON")?);
            c
        }
        _ => bail!("unknown fixture operation"),
    };
    let mut child = command
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;
    if !input.is_null() {
        child
            .stdin
            .take()
            .unwrap()
            .write_all(&serde_json::to_vec(&input)?)?
    }
    let output = child.wait_with_output()?;
    let mut response: Value = serde_json::from_slice(&output.stdout)
        .with_context(|| format!("{op} failed · {}", String::from_utf8_lossy(&output.stderr)))?;
    ensure!(response["ok"] == true, "{op} · {}", response["error"]);
    Ok(if op == "roles.reload" {
        response
    } else {
        response["data"].take()
    })
}

#[test]
#[ignore = "launched by TestNativeDesktopWorkflow with disposable fixtures"]
fn desktop_preset_native_workflow() -> Result<()> {
    let dir = PathBuf::from(std::env::var("DEERFLOW_DESKTOP_FIXTURE")?);
    ensure!(
        dir.join("isolated.fixture").is_file(),
        "missing isolated test root"
    );
    let mut paths = TeamPaths::discover();
    paths.data_dir = dir.join("agent-team");
    paths.config_path = dir.join("agent-team.toml");
    let cli = TeamCliClient::new(
        std::env::var("DEERFLOW_TEST_TEAM_MCP")?.into(),
        paths.config_path.clone(),
        BTreeMap::new(),
    );
    if let Ok(stage) = std::env::var("DEERFLOW_PRESET_STAGE") {
        return recover_preset(&dir, &paths, &cli, &stage);
    }
    let profiles = cli.list_profiles()?;
    let node = profiles
        .iter()
        .find(|p| p.name == "desktop")
        .context("no desktop node")?;
    let auto = matches!(node.permission.as_str(), "auto" | "full_access");
    ensure!(auto || node.permission == "ask", "unknown node limit");
    let count = super::client::PROBES.with(|n| n.get());
    ensure!(profiles.iter().all(|p| !p.connection_revision.is_empty()));
    for _ in 0..5 {
        assert_eq!(cli.list_profiles()?, profiles);
        cli.list_teams()?;
    }
    assert_eq!(count, super::client::PROBES.with(|n| n.get()));
    eprintln!("F06 stable CLI refreshes=5 inspect calls=0");
    let mut queue = presets::builtins();
    queue.swap(1, 2);
    for preset in queue {
        let key = preset.id.clone();
        eprintln!("Creating {key}");
        let name = preset.name.clone();
        let mapping = preset.mapping(&profiles);
        let draft = Draft {
            name,
            preset: Some(preset),
            mapping,
            ..Default::default()
        };
        let team = presets::create(
            &paths,
            &cli,
            draft,
            format!("test-{key}"),
            false,
            |op, input| fixture_command(&dir, op, input),
        )?;
        let detail = cli.show_team(&team.id)?;
        let members = detail.members;
        for m in &members {
            assert_eq!(
                super::turn::ceiling(&node.permission, &m.permission),
                Some(node.permission.as_str())
            );
            if auto {
                assert!(m.permission.is_empty());
            }
        }
        ensure!(
            members.len() >= 3 && members.iter().all(|m| !m.role.is_empty()),
            "unbound team"
        );
        let lead = members.iter().find(|m| m.seat == "lead").unwrap();
        let single: &[(&str, &str, bool)] = match key.as_str() {
            "dev-review" => &[("developer", "write_file", true)],
            "deep-research" => &[
                ("researcher", "web_search", true),
                ("researcher", "web_search", false),
                ("fact-checker", "web_fetch", true),
                ("fact-checker", "web_fetch", false),
            ],
            _ => &[],
        };
        for &(slot, operation, reject) in single {
            let member = members
                .iter()
                .find(|m| m.slot == slot)
                .context("missing slot")?;
            if auto && reject {
                continue;
            }
            let body = format!("single-{operation}-{reject}");
            let request = Collaboration {
                approval: node.permission.clone(),
                expected_profiles: [(node.name.clone(), node.connection_revision.clone())].into(),
                member_ids: vec![member.id.clone()],
                body: body.clone(),
                expected_team_revision: Some(team.revision),
                completion_policy: "free".into(),
                reply_to: None,
            };
            let plan = cli.collaborate(&team.id, "", &body, &request)?;
            let limit = Instant::now() + Duration::from_secs(45);
            let mut decided = false;
            loop {
                let timeline = cli.timeline(&plan.root)?;
                let turn = timeline.last().context("missing direct turn")?;
                assert_eq!(turn.member_ids, request.member_ids);
                assert_eq!(turn.completion_policy, "free");
                for step in &turn.steps {
                    ensure!(
                        !step.coordinating && step.member_id == member.id,
                        "unexpected participant"
                    );
                    if let Some(task) = &step.task {
                        for job in &task.waiting {
                            let prompt =
                                job.parsed_permission().context("missing authorization")?;
                            assert_eq!(prompt.approval["operation"], operation);
                            ensure!(!decided, "duplicate approval");
                            let option = prompt
                                .options
                                .iter()
                                .find(|o| o.kind == "allow_once")
                                .context("no single-use grant")?;
                            cli.approve_job(
                                &job.id,
                                job.approval_version,
                                Some(&option.option_id),
                                reject,
                            )?;
                            decided = true;
                        }
                    }
                }
                if turn.status == "completed" {
                    ensure!(
                        decided == !auto && turn.steps.len() == 1,
                        "missing direct approval or extra task"
                    );
                    let proof = &turn.steps[0].evidence;
                    ensure!(
                        proof["written"] != true && (proof["network"] == true) == !reject,
                        "unexpected effect {body} {proof}"
                    );
                    ensure!(
                        !dir.join("project/docs/declined.md").exists(),
                        "rejected write"
                    );
                    eprintln!("Verified {body} · one participant, automatic={auto}");
                    break;
                }
                ensure!(
                    Instant::now() < limit
                        && !matches!(
                            turn.status.as_str(),
                            "failed" | "blocked" | "cancelled" | "paused"
                        ),
                    "{} {} {}",
                    body,
                    turn.status,
                    turn.note
                );
                std::thread::sleep(Duration::from_millis(300))
            }
        }
        let mut ids: Vec<String> = members.iter().map(|m| m.id.clone()).collect();
        ids.rotate_left(1);
        let artifact = dir.join("project/docs/report.md");
        let mut cases = vec![match key.as_str() {
            "dev-review" => ("1B-rework", 2),
            "deep-research" => ("desktop-research", 2),
            "review-council" => ("desktop-panel", 0),
            _ => unreachable!(),
        }];
        if key == "review-council" {
            cases.push(("desktop-free", 0))
        }
        for (body, want_approvals) in cases {
            if body == "desktop-free" {
                ids.retain(|id| id != &lead.id)
            }
            let request = Collaboration {
                approval: node.permission.clone(),
                expected_profiles: [(node.name.clone(), node.connection_revision.clone())].into(),
                member_ids: ids.clone(),
                body: body.into(),
                expected_team_revision: Some(team.revision),
                completion_policy: if body == "desktop-free" {
                    "free".into()
                } else {
                    team.completion_policy.clone()
                },
                reply_to: None,
            };
            let plan = cli.collaborate(&team.id, "", body, &request)?;
            ensure!(
                cli.collaborate(&team.id, "", body, &request)?.root == plan.root,
                "duplicate plan"
            );
            let mut count = 0;
            let limit = Instant::now() + Duration::from_secs(165);
            loop {
                let turns = cli.timeline(&plan.root)?;
                let turn = turns.last().context("missing turn")?;
                ensure!(
                    turn.lead_id
                        == (if body == "desktop-free" {
                            &ids[0]
                        } else {
                            &lead.id
                        })
                        .as_str(),
                    "lead mismatch"
                );
                ensure!(
                    turn.member_ids == ids && turn.completion_policy == request.completion_policy,
                    "roster mismatch"
                );
                if body == "1B-rework" && turn.status == "completed" {
                    let edits = turn
                        .steps
                        .iter()
                        .filter(|s| s.step_purpose == "deliverable")
                        .collect::<Vec<_>>();
                    assert_eq!(edits.len(), 2);
                    for edit in edits {
                        assert_eq!(edit.grant["writeDirectories"], json!(["."]));
                        assert!(edit.grant["writeFiles"].is_null());
                    }
                    eprintln!("Workspace default verified on both implementation passes");
                }
                for stage in &turn.steps {
                    if let Some(task) = &stage.task {
                        for job in &task.waiting {
                            let perm = job.parsed_permission().context("missing approval")?;
                            let opt = perm
                                .options
                                .iter()
                                .find(|o| o.kind == "allow_once")
                                .context("no single approval")?;
                            ensure!(!auto, "automatic turn requested confirmation");
                            let operation = perm.approval["operation"].as_str().unwrap_or_default();
                            let effect =
                                matches!(operation, "str_replace" | "web_search" | "write_file");
                            ensure!(
                                effect
                                    || operation == "read_file"
                                    || matches!(
                                        perm.approval["mcpTool"].as_str(),
                                        Some(
                                            "read_team_context"
                                                | "read_team_result"
                                                | "submit_verdict"
                                        )
                                    ),
                                "unexpected operation {operation}"
                            );
                            if effect && body == "1B-rework" {
                                assert_eq!(
                                    std::fs::read_to_string(&artifact)?,
                                    if count == 0 { "total 41" } else { "total 42" }
                                )
                            }
                            cli.approve_job(
                                &job.id,
                                job.approval_version,
                                Some(&opt.option_id),
                                false,
                            )?;
                            count += usize::from(effect);
                        }
                    }
                }
                if turn.status == "completed" {
                    assert_eq!(count, if auto { 0 } else { want_approvals });
                    assert!(turn.missing.is_empty());
                    for s in &turn.steps {
                        assert!(!s.coordinating);
                        assert_eq!(
                            s.effective_config["role"],
                            s.participant.as_ref().unwrap().role
                        );
                    }
                    match body {
                        "1B-rework" => {
                            assert_eq!(turn.steps.len(), 4);
                            assert_eq!(
                                turn.steps[1].evidence["verdict"]["verdict"],
                                "changes_requested"
                            );
                            assert_eq!(turn.steps[3].evidence["verdict"]["verdict"], "pass");
                            assert_ne!(
                                turn.steps[0].artifact_revision,
                                turn.steps[2].artifact_revision
                            );
                            assert_eq!(std::fs::read_to_string(&artifact)?, "total 43");
                        }
                        "desktop-panel" | "desktop-free" => {
                            assert_eq!(turn.steps.len(), 2);
                            assert_ne!(turn.steps[0].member_id, turn.steps[1].member_id);
                            assert!(turn.steps.iter().all(|s| s.evidence["written"] != true));
                        }
                        _ => {
                            assert_eq!(turn.steps.len(), 3);
                            assert_eq!(turn.steps[0].evidence["network"], true);
                            assert_eq!(
                                turn.steps[1].artifact_revision,
                                turn.steps[2].artifact_revision
                            );
                            assert_eq!(turn.steps[2].evidence["verdict"]["verdict"], "pass");
                            assert!(
                                std::fs::read_to_string(dir.join("project/docs/research.md"))?
                                    .contains("https://research.example/source")
                            );
                        }
                    }
                    eprintln!(
                        "Completed {body} · {} stages · {count} approvals",
                        turn.steps.len()
                    );
                    break;
                }
                ensure!(
                    Instant::now() < limit
                        && !matches!(
                            turn.status.as_str(),
                            "paused" | "failed" | "blocked" | "cancelled" | "needs_reply"
                        ),
                    "{} · {} · {} · {:?} · {:?}",
                    body,
                    turn.status,
                    turn.note,
                    turn.missing,
                    turn.steps.iter().map(|s| &s.error).collect::<Vec<_>>()
                );
                std::thread::sleep(Duration::from_millis(350))
            }
        }
    }
    for stage in ["write", "apply", "response", "finish"] {
        let result = Command::new(std::env::current_exe()?)
            .args(["--ignored", "--nocapture", "desktop_preset_native_workflow"])
            .env("DEERFLOW_PRESET_STAGE", stage)
            .output()?;
        ensure!(
            result.status.success() && String::from_utf8_lossy(&result.stdout).contains("1 passed"),
            "reopen {stage}: {} {}",
            String::from_utf8_lossy(&result.stderr),
            String::from_utf8_lossy(&result.stdout)
        );
        eprintln!("F03 reopened client · {stage}");
    }
    let reuse = Draft {
        name: "Reuse configured role".into(),
        preset: Some(presets::builtins().remove(0)),
        mapping: BTreeMap::from([("main".into(), "desktop".into())]),
        ..Default::default()
    };
    let old = fixture_command(&dir, "snapshot", Value::Null)?;
    let bound = presets::create(&paths, &cli, reuse, "reuse".into(), false, |op, input| {
        ensure!(
            matches!(op, "manage" | "snapshot"),
            "attempted to overwrite role"
        );
        fixture_command(&dir, op, input)
    })?;
    let role = &old["subagents"]["custom_agents"]["architect"];
    assert!(role["tools"].is_null(), "{role}");
    assert!(
        cli.show_team(&bound.id)?
            .members
            .iter()
            .any(|m| m.role == "architect")
    );
    assert_eq!(
        old["config_revision"],
        fixture_command(&dir, "snapshot", Value::Null)?["config_revision"]
    );
    eprintln!("F04 existing unrestricted role reused without overwrite");
    Ok(())
}

// Each fault runs in a fresh client process. Only the persisted creation
// journal and the disposable daemon survive across attempts.
fn recover_preset(
    dir: &std::path::Path,
    paths: &TeamPaths,
    cli: &TeamCliClient,
    stage: &str,
) -> Result<()> {
    struct Host<'a> {
        cli: &'a TeamCliClient,
        lose_reply: bool,
    }
    impl presets::PresetHost for Host<'_> {
        fn inspect(&self, profile: &str) -> Result<Value> {
            self.cli.inspect(profile)
        }
        fn create_team(
            &self,
            name: &str,
            goal: &str,
            id: &str,
            roster: &Value,
        ) -> Result<super::client::TeamInfo> {
            let team = self.cli.create_team(name, goal, id, roster)?;
            ensure!(!self.lose_reply, "lost creation response");
            Ok(team)
        }
    }
    let name = "Recovery fixture";
    let draft = Draft {
        name: name.into(),
        preset: Some(presets::builtins().remove(0)),
        mapping: BTreeMap::from([("main".into(), "desktop".into())]),
        independent: true,
        ..Default::default()
    };
    let previous = presets::Progress::pending(&paths.creation_path())?;
    let expected = match stage {
        "write" => None,
        "apply" => Some("preflight"),
        "response" => Some("saved"),
        "finish" => Some("applied"),
        _ => bail!("unknown recovery fixture"),
    };
    assert_eq!(previous.as_ref().map(|p| p.phase()), expected);
    if let Some(p) = previous {
        assert_eq!(p.draft, draft);
        assert_eq!(p.request_id, "retry-write");
    }
    let host = Host {
        cli,
        lose_reply: stage == "response",
    };
    let created = presets::create(
        paths,
        &host,
        draft,
        format!("retry-{stage}"),
        false,
        |op, input| {
            if stage == "write" && op == "save" {
                bail!("fixture refused write")
            }
            if stage == "apply" && op == "roles.reload" {
                bail!("fixture refused apply")
            }
            ensure!(op != "save" || stage == "apply", "repeated save");
            ensure!(
                op != "roles.reload" || stage == "response",
                "repeated apply"
            );
            ensure!(
                stage != "finish",
                "unexpected configuration request on final retry"
            );
            fixture_command(dir, op, input)
        },
    );
    let teams: Vec<_> = cli
        .list_teams()?
        .into_iter()
        .filter(|t| t.name == name)
        .collect();
    assert_eq!(
        teams.len(),
        usize::from(matches!(stage, "response" | "finish"))
    );
    if stage == "finish" {
        assert_eq!(created?.id, teams[0].id);
        ensure!(
            presets::Progress::pending(&paths.creation_path())?.is_none(),
            "stale pending entry"
        );
        let node = cli.inspect("desktop")?;
        let roles = node["roles"].as_array().context("roles")?;
        assert_eq!(
            roles
                .iter()
                .filter(|r| r["value"]
                    .as_str()
                    .is_some_and(|name| name.starts_with("team-dev-review-")))
                .count(),
            3
        );
    } else {
        let err = created.unwrap_err().to_string();
        ensure!(
            err.contains(if stage == "response" {
                "lost creation response"
            } else {
                "fixture refused"
            }),
            "{err}"
        );
    }
    Ok(())
}

fn remap_preset(root: &std::path::Path, cli: &TeamCliClient) -> Result<()> {
    let mut paths = TeamPaths::discover();
    paths.data_dir = root.join("agent-team");
    paths.config_path = root.join("agent-team.toml");
    let mut draft = Draft {
        name: "Missing role".into(),
        preset: Some(presets::builtins().remove(0)),
        mapping: BTreeMap::from([("main".into(), "guest".into())]),
        ..Default::default()
    };
    let err = presets::create(
        &paths,
        cli,
        draft.clone(),
        "no-role".into(),
        false,
        |op, _| match op {
            "manage" => Ok(json!({"team_node_id":"not-the-guest"})),
            "snapshot" => Ok(json!({})),
            _ => bail!("unexpected remote write"),
        },
    )
    .unwrap_err();
    ensure!(
        err.to_string().contains("missing role"),
        "unexpected remote validation: {err}"
    );
    draft.materials_only = true;
    draft.name = "Read-only materials".into();
    draft.mapping.insert("main".into(), "automatic".into());
    let only = presets::create(&paths, cli, draft, "materials".into(), false, |_, _| {
        bail!("attempted to publish roles")
    })?;
    let readback = cli.show_team(&only.id)?;
    ensure!(
        readback.team.completion_policy == "free"
            && readback.members.len() == 3
            && readback
                .members
                .iter()
                .all(|m| m.permission == "deny" && m.role.is_empty() && m.model.is_empty()),
        "materials widened the automatic node"
    );
    let source=cli.create_team("Source fixture","check","source",&json!({"completionPolicy":"implementation_review","members":[
        {"name":"Developer","seat":"lead","slot":"developer","role":"developer","profile":"writer"},
        {"name":"Reviewer","seat":"reviewer","slot":"reviewer","role":"reader","profile":"guest","permission":"deny"}
    ]}))?;
    let detail = cli.show_team(&source.id)?;
    let preset = presets::Preset::export(&detail.team, &detail.members.iter().collect::<Vec<_>>())?;
    assert_eq!(preset.nodes.len(), 2);
    let file = paths.presets_path();
    presets::Library::append(&file, 0, preset.clone())?;
    let saved = presets::Library::load(&file)?.presets.remove(0);
    assert_eq!(saved, preset);
    let encoded = std::fs::read_to_string(file)?;
    for key in [
        "writeFiles",
        "webTools",
        "extraTools",
        "remote_url",
        "token_env",
        "workspace",
        "system_prompt",
    ] {
        ensure!(!encoded.contains(key), "stored {key}")
    }
    let mapping = saved
        .nodes
        .iter()
        .map(|n| {
            (
                n.key.clone(),
                if n.suggested_profile == "writer" {
                    "guest".into()
                } else {
                    "writer".into()
                },
            )
        })
        .collect();
    let mut copy = Draft {
        name: "Remapped".into(),
        mapping,
        preset: Some(saved),
        ..Default::default()
    };
    copy.preset.as_mut().unwrap().members[0].model = "unavailable".into();
    let err = presets::create(
        &paths,
        cli,
        copy.clone(),
        "invalid-model".into(),
        false,
        |_, _| bail!("unexpected save"),
    )
    .unwrap_err();
    ensure!(
        err.to_string().contains("missing model"),
        "unexpected model validation: {err}"
    );
    copy.preset.as_mut().unwrap().members[0].model.clear();
    let team = presets::create(&paths, cli, copy, "remapped".into(), false, |_, _| {
        bail!("unexpected save")
    })?;
    let checked = cli.show_team(&team.id)?;
    assert_eq!(checked.team.completion_policy, "implementation_review");
    assert_eq!(checked.members.len(), 2);
    for m in checked.members {
        match m.slot.as_str() {
            "developer" => ensure!(
                m.profile == "guest" && m.role == "developer" && m.seat == "lead",
                "developer mapping"
            ),
            "reviewer" => ensure!(
                m.profile == "writer" && m.role == "reader" && m.seat == "reviewer",
                "reviewer mapping"
            ),
            _ => bail!("unexpected slot"),
        }
    }
    eprintln!(
        "F04/F05 missing role refused, skipped roles read-only, saved and remapped two live nodes"
    );
    Ok(())
}

#[test]
#[ignore = "launched by TestDesktopGuestRecovery with an isolated Linux gateway"]
fn desktop_gateway_recovery() -> Result<()> {
    let root = PathBuf::from(std::env::var("DEERFLOW_DESKTOP_FIXTURE")?);
    ensure!(
        root.join("isolated.fixture").is_file(),
        "missing test marker"
    );
    let cli = TeamCliClient::new(
        std::env::var("DEERFLOW_TEST_TEAM_MCP")?.into(),
        root.join("agent-team.toml"),
        BTreeMap::new(),
    );
    remap_preset(&root, &cli)?;
    let node = cli.inspect("guest")?;
    ensure!(
        node["nodeId"].is_string() && node["workspaceKey"].is_string(),
        "gateway identity"
    );
    let team=cli.create_team("Remote","Remote writer","h04",&json!({"completionPolicy":"free","members":[{"name":"Writer","role":"author","profile":"guest","permission":"ask"}]}))?;
    let writer = cli.show_team(&team.id)?.members.remove(0);
    for i in 0..2 {
        let request = Collaboration {
            approval: "auto".into(),
            expected_profiles: Default::default(),
            member_ids: vec![writer.id.clone()],
            body: "restart-write".into(),
            expected_team_revision: Some(team.revision),
            completion_policy: "free".into(),
            reply_to: None,
        };
        let plan = cli.collaborate(&team.id, "", &format!("gateway-{i}"), &request)?;
        let deadline = Instant::now() + Duration::from_secs(170);
        let mut first: Option<(String, i64)> = None;
        let mut approved = false;
        loop {
            let turns = cli.timeline(&plan.root)?;
            let turn = turns.last().context("missing direct task")?;
            let step = turn.steps.first().context("missing writer")?;
            if let Some(task) = &step.task {
                for pending in &task.waiting {
                    let perm = pending.parsed_permission().context("missing permission")?;
                    ensure!(
                        perm.approval["operation"] == "write_file"
                            && perm.approval["normalizedTarget"] == "restarted.txt",
                        "unexpected target"
                    );
                    if let Some((ref id, original)) = first {
                        ensure!(id == &pending.id, "new job after reconnect");
                        if pending.approval_version > original
                            && root.join(format!("restarted-{i}")).is_file()
                        {
                            ensure!(i == 0 && !approved, "duplicate approval or role changed");
                            let once = &perm
                                .options
                                .iter()
                                .find(|o| o.kind == "allow_once")
                                .context("missing allow_once")?
                                .option_id;
                            ensure!(
                                cli.approve_job(id, original, Some(once), false).is_err(),
                                "stale decision accepted"
                            );
                            cli.approve_job(id, pending.approval_version, Some(once), false)?;
                            approved = true;
                        }
                    } else {
                        first = Some((pending.id.clone(), pending.approval_version));
                        std::fs::write(root.join(format!("waiting-{i}")), pending.id.as_bytes())?;
                    }
                }
            }
            if i == 0 && turn.status == "completed" {
                ensure!(
                    approved && step.evidence["written"] == true,
                    "missing write receipt"
                );
                break;
            }
            if i == 1 && step.status == "failed" {
                ensure!(
                    first.is_some() && !approved && step.error.contains("role_changed"),
                    "wrong failure {}",
                    step.error
                );
                break;
            }
            ensure!(
                Instant::now() < deadline
                    && !matches!(
                        turn.status.as_str(),
                        "paused" | "failed" | "blocked" | "cancelled" | "completed"
                    ),
                "gateway case {i} · {} · {} · {}",
                turn.status,
                turn.note,
                step.error
            );
            std::thread::sleep(Duration::from_millis(250));
        }
        eprintln!("gateway case {i} · approved once = {approved}");
    }
    Ok(())
}
