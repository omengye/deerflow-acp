use std::collections::{BTreeMap, HashMap};
use std::process::Command;

use anyhow::{Context as _, anyhow, bail};
use serde::{Deserialize, Serialize};

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct ProfileInfo {
    pub name: String,
    #[serde(default)]
    pub connection_revision: String,
    #[serde(default)]
    pub workspace: String,
    #[serde(default)]
    pub permission: String,
    #[serde(default)]
    pub description: String,
    #[serde(default, alias = "remote_url")]
    pub remote_url: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct TeamInfo {
    #[serde(default)]
    pub revision: i64,
    #[serde(default)]
    pub completion_policy: String,
    #[serde(default)]
    pub preset_id: String,
    pub id: String,
    pub name: String,
    #[serde(default)]
    pub goal: String,
    #[serde(default)]
    pub created_at: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct MemberInfo {
    #[serde(default)]
    pub role: String,
    #[serde(default)]
    pub seat: String,
    #[serde(default)]
    pub slot: String,
    #[serde(default)]
    pub permission: String,
    #[serde(default)]
    pub model: String,
    #[serde(default)]
    pub reasoning_effort: String,
    #[serde(default)]
    pub incarnation: i64,
    pub team_id: String,
    pub id: String,
    pub name: String,
    pub profile: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub removed: bool,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct JobInfo {
    pub id: String,
    #[serde(default)]
    pub team_id: String,
    #[serde(default)]
    pub member_id: String,
    #[serde(default)]
    pub source_member_id: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub root: String,
    #[serde(default)]
    pub parent_id: String,
    #[serde(default)]
    pub text: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub session_id: String,
    #[serde(default)]
    pub message_id: String,
    #[serde(default)]
    pub run_id: String,
    #[serde(default)]
    pub result: String,
    #[serde(default)]
    pub result_truncated: bool,
    #[serde(default)]
    pub error: String,
    #[serde(default)]
    pub permission: String,
    #[serde(default)]
    pub scope_id: String,
    #[serde(default)]
    pub approval_version: i64,
    #[serde(default)]
    pub profile: String,
    #[serde(default)]
    pub tools_used: bool,
    #[serde(default)]
    pub timeout_minutes: i64,
    #[serde(default)]
    pub timed_out: bool,
    #[serde(default)]
    pub created_at: String,
    #[serde(default)]
    pub completed_at: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct PermissionOption {
    pub option_id: String,
    pub name: String,
    #[serde(default)]
    pub kind: String,
}

fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: serde::Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct PermissionPrompt {
    #[serde(default)]
    pub approval: serde_json::Value,
    #[serde(default)]
    pub policy_revision: i64,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub subject: serde_json::Value,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub options: Vec<PermissionOption>,
}

impl JobInfo {
    pub fn parsed_permission(&self) -> Option<PermissionPrompt> {
        let raw = self.permission.trim();
        if raw.is_empty() {
            return None;
        }
        serde_json::from_str::<PermissionPrompt>(raw).ok()
    }
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct TeamShowResponse {
    pub team: TeamInfo,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub members: Vec<MemberInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub jobs: Vec<JobInfo>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct ReceiptView {
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub job_id: String,
    #[serde(default)]
    pub source_member_id: String,
    #[serde(default)]
    pub member_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub text: String,
    #[serde(default)]
    pub result_preview: String,
    #[serde(default)]
    pub error: String,
    #[serde(default)]
    pub tools_used: bool,
    #[serde(default)]
    pub profile: String,
    #[serde(default)]
    pub completed_at: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct ToolCallInfo {
    #[serde(default)]
    pub seq: i64,
    #[serde(default)]
    pub call_id: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub receipt_state: String,
    #[serde(default)]
    pub summary: String,
    #[serde(default)]
    pub error: String,
    #[serde(default)]
    pub started_at: String,
    #[serde(default)]
    pub completed_at: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct TaskStep {
    pub id: String,
    #[serde(default)]
    pub parent_id: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub member_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub tools_used: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub tool_calls: Vec<ToolCallInfo>,
    #[serde(default)]
    pub profile: String,
    #[serde(default)]
    pub reason: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct TaskInfo {
    pub root: String,
    #[serde(default)]
    pub team_id: String,
    #[serde(default)]
    pub member_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub answer: Option<JobInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub waiting: Vec<JobInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub blocked: Vec<JobInfo>,
    #[serde(default)]
    pub jobs: usize,
    #[serde(default)]
    pub unfinished: usize,
    #[serde(default)]
    pub history_expired: bool,
    #[serde(default)]
    pub cursor: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub receipts: Vec<ReceiptView>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub outcomes: HashMap<String, usize>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub steps: Vec<TaskStep>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct TaskEnvelope {
    pub schema_version: i32,
    pub task: TaskInfo,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct JobEnvelope {
    pub schema_version: i32,
    pub job: JobInfo,
}

#[cfg(test)]
#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct TeamEvent {
    pub seq: i64,
    #[serde(default)]
    pub team_id: String,
    #[serde(default)]
    pub root: String,
    #[serde(default)]
    pub job_id: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub at: String,
}

#[cfg(test)]
#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct EventsEnvelope {
    pub schema_version: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub events: Vec<TeamEvent>,
    #[serde(default)]
    pub cursor: i64,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct MemberAddEnvelope {
    pub member: MemberInfo,
    #[serde(default)]
    pub created: bool,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct JobResultDetail {
    pub id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub member_id: String,
    #[serde(default)]
    pub profile: String,
    #[serde(default)]
    pub text: String,
    #[serde(default)]
    pub output: String,
    #[serde(default)]
    pub error: String,
    #[serde(default)]
    pub result_truncated: bool,
    #[serde(default)]
    pub completed_at: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub tool_calls: Vec<ToolCallInfo>,
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct ThreadInfo {
    pub root: String,
    pub version: String,
    pub team_id: String,
    pub title: String,
    pub member_id: String,
    pub member_name: String,
    pub status: String,
    pub updated_at: String,
}

#[derive(Deserialize)]
pub struct ThreadIndex {
    pub threads: Vec<ThreadInfo>,
    pub running: bool,
}

#[derive(Clone, Debug, Deserialize)]
pub struct Turn {
    #[serde(default)]
    pub approval: String,
    #[serde(default, rename = "leadId")]
    pub lead_id: String,
    #[serde(default, rename = "completionPolicy")]
    pub completion_policy: String,
    #[serde(default)]
    pub missing: Vec<String>,
    pub id: String,
    #[serde(rename = "memberIds")]
    pub member_ids: Vec<String>,
    pub body: String,
    pub status: String,
    #[serde(default)]
    pub planning: bool,
    #[serde(default, rename = "planningSince")]
    pub planning_since: String,
    #[serde(default, rename = "waitReason")]
    pub wait_reason: String,
    #[serde(default)]
    pub note: String,
    pub steps: Vec<Stage>,
}

impl Turn {
    pub fn question(&self) -> Option<&str> {
        let note = self.note.trim();
        (self.status == "needs_reply" && !self.id.is_empty() && !note.is_empty()).then_some(note)
    }

    // The coordinator sometimes repeats the member's opening question verbatim.
    // Keep any additional context and the original answer in the task details.
    pub fn member_text<'a>(&self, output: &'a str) -> &'a str {
        let Some(question) = self.question() else {
            return output;
        };
        let text = output.trim();
        if text == question {
            return "";
        }
        if let Some(rest) = text.strip_prefix(question)
            && (question.ends_with(['?', '？', '。', '!', '！'])
                || rest.starts_with(char::is_whitespace))
        {
            return rest.trim_start();
        }
        if let Some(rest) = text.strip_suffix(question)
            && (rest.ends_with(char::is_whitespace) || rest.ends_with(['。', '.', '!', '！']))
        {
            return rest.trim_end();
        }
        output
    }
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Stage {
    #[serde(default)]
    pub effective_config: serde_json::Value,
    #[serde(default)]
    pub step_purpose: String,
    #[serde(default)]
    pub artifact_revision: String,
    #[serde(default)]
    pub policy_revision: i64,
    #[serde(default)]
    pub participant: Option<MemberInfo>,
    #[cfg(test)]
    #[serde(default)]
    pub grant: serde_json::Value,
    #[serde(default)]
    pub evidence: serde_json::Value,
    pub member_id: String,
    pub index: usize,
    #[serde(default)]
    pub coordinating: bool,
    #[serde(default)]
    pub restart_profile: String,
    #[serde(default)]
    pub can_skip: bool,
    pub status: String,
    pub attempt: usize,
    #[serde(default)]
    pub error: String,
    pub task: Option<TaskInfo>,
}

#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Collaboration {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub approval: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub expected_profiles: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub expected_team_revision: Option<i64>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub completion_policy: String,
    pub body: String,
    pub member_ids: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reply_to: Option<String>,
}

#[derive(Deserialize)]
pub struct SubmittedPlan {
    pub root: String,
}

#[derive(Clone, Debug)]
pub struct TeamCliClient {
    bin: std::path::PathBuf,
    config_path: std::path::PathBuf,
    tokens: BTreeMap<String, String>,
}

#[cfg(test)]
std::thread_local! {
    pub(super) static PROBES: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

impl TeamCliClient {
    pub fn new(
        bin: std::path::PathBuf,
        config_path: std::path::PathBuf,
        tokens: BTreeMap<String, String>,
    ) -> Self {
        Self {
            bin,
            config_path,
            tokens,
        }
    }

    fn run_raw(&self, args: &[&str]) -> anyhow::Result<String> {
        self.run_with_input(args, None)
    }

    fn run_with_input(&self, args: &[&str], input: Option<&[u8]>) -> anyhow::Result<String> {
        let mut command = Command::new(&self.bin);
        command.arg("--config").arg(&self.config_path).args(args);
        for (env_name, secret) in &self.tokens {
            if !env_name.trim().is_empty() && !secret.is_empty() {
                command.env(env_name.trim(), secret);
            }
        }
        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            command.creation_flags(0x0800_0000);
        }
        let output = if let Some(data) = input {
            use std::io::Write;
            use std::process::Stdio;
            let mut child = command
                .stdin(Stdio::piped())
                .stdout(Stdio::piped())
                .stderr(Stdio::piped())
                .spawn()?;
            let write = child
                .stdin
                .take()
                .context(crate::i18n::label("deerflow.team.input_unavailable"))?
                .write_all(data);
            let output = child.wait_with_output()?;
            if output.status.success() {
                write?;
            }
            output
        } else {
            command
                .output()
                .with_context(|| tr!("deerflow.team.command_failed", path = self.bin.display()))?
        };
        let stdout = String::from_utf8_lossy(&output.stdout).trim().to_owned();
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        if !output.status.success() {
            let detail = if !stderr.is_empty() {
                stderr
            } else if !stdout.is_empty() {
                stdout
            } else {
                tr!(
                    "deerflow.team.exit_code",
                    code = format!("{:?}", output.status.code())
                )
            };
            if let Ok(value) = serde_json::from_str::<serde_json::Value>(&detail) {
                let err = value.get("error").unwrap_or(&value);
                if let Some(msg) = err["message"].as_str() {
                    bail!("{} · {msg}", err["kind"].as_str().unwrap_or("agent-team"))
                }
            }
            bail!("{detail}");
        }
        Ok(stdout)
    }

    fn run_json<T: for<'de> Deserialize<'de>>(&self, args: &[&str]) -> anyhow::Result<T> {
        let raw = self.run_raw(args)?;
        if raw.is_empty() {
            bail!(crate::i18n::label("deerflow.team.empty_json"));
        }
        serde_json::from_str(&raw)
            .map_err(|err| anyhow!(tr!("deerflow.team.parse_json", err = err)))
    }

    pub fn list_profiles(&self) -> anyhow::Result<Vec<ProfileInfo>> {
        let parsed: Option<Vec<ProfileInfo>> = self.run_json(&["profiles", "--json"])?;
        Ok(parsed.unwrap_or_default())
    }

    pub fn validate_config(&self) -> anyhow::Result<Vec<ProfileInfo>> {
        self.list_profiles()
    }

    pub fn list_teams(&self) -> anyhow::Result<Vec<TeamInfo>> {
        let parsed: Option<Vec<TeamInfo>> = self.run_json(&["team", "list", "--json"])?;
        Ok(parsed.unwrap_or_default())
    }

    pub fn show_team(&self, team_id_or_name: &str) -> anyhow::Result<TeamShowResponse> {
        self.run_json(&["team", "show", team_id_or_name, "--json"])
    }

    pub fn inspect(&self, profile: &str) -> anyhow::Result<serde_json::Value> {
        #[cfg(test)]
        PROBES.with(|n| n.set(n.get() + 1));
        let mut response: serde_json::Value =
            self.run_json(&["profiles", "inspect", profile, "--json"])?;
        let data = response["profiles"][profile].take();
        if let Some(message) = data["error"]["message"].as_str() {
            bail!("{message}")
        }
        if !data["nodeId"].is_string() || !data["catalogRevision"].is_string() {
            bail!("Invalid node capabilities")
        }
        Ok(data)
    }

    pub fn create_team(
        &self,
        name: &str,
        goal: &str,
        request_id: &str,
        roster: &serde_json::Value,
    ) -> anyhow::Result<TeamInfo> {
        let bytes = serde_json::to_vec(roster)?;
        let out = self.run_with_input(
            &[
                "team",
                "create",
                "--name",
                name,
                "--goal",
                goal,
                "--request-id",
                request_id,
                "--members-json",
                "-",
                "--json",
            ],
            Some(&bytes),
        )?;
        Ok(serde_json::from_str(&out)?)
    }

    pub fn update_team(
        &self,
        original: &TeamInfo,
        name: &str,
        goal: &str,
    ) -> anyhow::Result<TeamInfo> {
        // Only write edited fields. An explicit empty goal clears the old value.
        if name == original.name && goal == original.goal {
            return Ok(original.clone());
        }
        let mut args = vec!["team", "update", original.id.as_str(), "--json"];
        if name != original.name {
            args.extend(["--name", name]);
        }
        if goal != original.goal {
            args.extend(["--goal", goal]);
        }
        self.run_json(&args)
    }

    pub fn clear_approvals(&self, team_id: &str) -> anyhow::Result<()> {
        self.run_raw(&["team", "clear-approvals", team_id])?;
        Ok(())
    }

    pub fn delete_team(&self, team_id: &str) -> anyhow::Result<()> {
        self.run_raw(&["team", "delete", team_id])?;
        Ok(())
    }

    pub fn save_member(
        &self,
        team_id: &str,
        revision: i64,
        member: Option<&str>,
        spec: &serde_json::Value,
    ) -> anyhow::Result<MemberAddEnvelope> {
        let rev = revision.to_string();
        let mut args = if let Some(id) = member {
            vec!["member", "update", team_id, id, "--patch-json", "-"]
        } else {
            vec!["member", "add", team_id, "--member-json", "-"]
        };
        args.extend(["--expected-revision", &rev, "--json"]);
        let out = self.run_with_input(&args, Some(&serde_json::to_vec(spec)?))?;
        Ok(serde_json::from_str(&out)?)
    }

    pub fn remove_member(
        &self,
        team_id: &str,
        member_id_or_name: &str,
    ) -> anyhow::Result<MemberInfo> {
        self.run_json(&["member", "remove", team_id, member_id_or_name, "--json"])
    }

    pub fn thread_index(&self) -> anyhow::Result<ThreadIndex> {
        self.run_json(&["task", "threads", "--with-status"])
            .context(crate::i18n::label("deerflow.team.read_chat"))
    }

    pub fn timeline(&self, root: &str) -> anyhow::Result<Vec<Turn>> {
        self.run_json(&["task", "timeline", root])
    }

    pub fn collaborate(
        &self,
        team: &str,
        root: &str,
        id: &str,
        request: &Collaboration,
    ) -> anyhow::Result<SubmittedPlan> {
        let raw = self.run_with_input(
            &[
                "task",
                "collaborate",
                "--request-id",
                id,
                "--thread",
                root,
                team,
            ],
            Some(&serde_json::to_vec(request)?),
        )?;
        Ok(serde_json::from_str(&raw)?)
    }

    pub fn change_thread(
        &self,
        thread: &ThreadInfo,
        op: &str,
        title: &str,
        run: &str,
        index: usize,
        attempt: usize,
    ) -> anyhow::Result<()> {
        self.run_raw(&[
            "task",
            op,
            "--team",
            &thread.team_id,
            "--expected",
            &thread.version,
            "--title",
            title,
            "--run",
            run,
            "--index",
            &index.to_string(),
            "--attempt",
            &attempt.to_string(),
            &thread.root,
        ])?;
        Ok(())
    }

    pub fn approve_job(
        &self,
        job_id: &str,
        approval_version: i64,
        option_id: Option<&str>,
        reject: bool,
    ) -> anyhow::Result<JobInfo> {
        let version = approval_version.to_string();
        let mut owned_args = vec![
            "task".to_owned(),
            "approve".to_owned(),
            job_id.to_owned(),
            "--version".to_owned(),
            version,
        ];
        if reject {
            owned_args.push("--reject".to_owned());
        } else if let Some(opt) = option_id.map(str::trim).filter(|s| !s.is_empty()) {
            owned_args.push("--option".to_owned());
            owned_args.push(opt.to_owned());
        } else {
            bail!(crate::i18n::label("deerflow.team.approval_required"));
        }
        let refs = owned_args.iter().map(String::as_str).collect::<Vec<_>>();
        let env: JobEnvelope = self.run_json(&refs)?;
        Ok(env.job)
    }

    pub fn cancel_task(&self, root_id: &str) -> anyhow::Result<TaskInfo> {
        let env: TaskEnvelope = self.run_json(&["task", "cancel", root_id])?;
        Ok(env.task)
    }

    pub fn job_result(&self, job_id: &str) -> anyhow::Result<JobResultDetail> {
        self.run_json(&["result", job_id, "--json"])
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reply_card_keeps_member_context_and_sends_the_original_turn_id() {
        let mut turn: Turn = serde_json::from_str(
            r#"{"memberIds":["m"],"id":"r1","body":"查明天气温","status":"needs_reply","note":"哪个城市？","steps":[]}"#,
        ).unwrap();
        assert_eq!(turn.question(), Some("哪个城市？"));
        assert_eq!(
            turn.member_text("哪个城市？ 提供城市名称即可。"),
            "提供城市名称即可。"
        );
        assert_eq!(turn.member_text("需要定位。哪个城市？"), "需要定位。");
        assert_eq!(turn.member_text("哪个城市？"), "");
        assert_eq!(turn.member_text("还有几天？"), "还有几天？");
        let reply = Collaboration {
            approval: String::new(),
            expected_profiles: BTreeMap::new(),
            expected_team_revision: None,
            completion_policy: String::new(),
            body: "杭州 @home".into(),
            member_ids: vec![],
            reply_to: Some(turn.id.clone()),
        };
        assert_eq!(
            serde_json::to_value(reply).unwrap(),
            serde_json::json!({"body":"杭州 @home","memberIds":[],"replyTo":"r1"})
        );
        turn.status = "completed".into();
        assert_eq!(turn.question(), None);
        assert_eq!(turn.member_text("哪个城市？"), "哪个城市？");
    }

    #[test]
    fn parses_team_show_and_task_envelopes() {
        let team_show_json = r#"{
            "team": {"id": "team-1", "name": "架构评审组", "goal": "跨主机检索与审校", "createdAt": "2026-12-10T10:00:00Z"},
            "members": [
                {"teamId": "team-1", "id": "m-1", "name": "coordinator", "profile": "desktop", "description": "主控", "removed": false},
                {"teamId": "team-1", "id": "m-2", "name": "gpu-node", "profile": "worker-gpu", "description": "远端节点", "removed": false}
            ],
            "jobs": [
                {"id": "j-1", "teamId": "team-1", "memberId": "m-1", "kind": "send", "root": "j-1", "text": "核查配置", "status": "waiting_approval", "permission": "{\"title\":\"写入文件\",\"options\":[{\"optionId\":\"allow-once\",\"name\":\"本次允许\",\"kind\":\"allow_once\"}]}", "approvalVersion": 2, "profile": "desktop"}
            ]
        }"#;
        let show: TeamShowResponse = serde_json::from_str(team_show_json).unwrap();
        assert_eq!(show.team.name, "架构评审组");
        assert_eq!(show.members.len(), 2);
        let perm = show.jobs[0].parsed_permission().unwrap();
        assert_eq!(perm.title, "写入文件");
        assert_eq!(perm.options[0].option_id, "allow-once");

        let task_json = r#"{
            "schemaVersion": 1,
            "task": {
                "root": "j-1",
                "teamId": "team-1",
                "memberId": "m-1",
                "status": "completed",
                "answer": {"id": "j-1", "status": "completed", "result": "核查完成"},
                "jobs": 2,
                "unfinished": 0,
                "outcomes": {"completed": 2},
                "steps": [
                    {"id": "j-1", "kind": "send", "memberId": "m-1", "status": "completed", "profile": "desktop"},
                    {"id": "j-2", "parentId": "j-1", "kind": "handoff", "memberId": "m-2", "status": "completed", "toolsUsed": true, "profile": "worker-gpu", "reason": "远端构建"}
                ]
            }
        }"#;
        let task_env: TaskEnvelope = serde_json::from_str(task_json).unwrap();
        assert_eq!(task_env.task.outcomes["completed"], 2);
        assert_eq!(task_env.task.answer.as_ref().unwrap().result, "核查完成");
        assert_eq!(task_env.task.steps.len(), 2);
        assert!(task_env.task.steps[1].tool_calls.is_empty());

        let rich_json = r#"{
            "schemaVersion": 1,
            "task": {
                "root": "j-1",
                "status": "running",
                "steps": [
                    {
                        "id": "j-1",
                        "kind": "request",
                        "memberId": "m-1",
                        "status": "running",
                        "toolsUsed": true,
                        "toolCalls": [
                            {
                                "seq": 1,
                                "callId": "c-1",
                                "name": "read_file",
                                "status": "completed",
                                "summary": "README.md",
                                "startedAt": "2026-12-12T00:00:00Z",
                                "completedAt": "2026-12-12T00:00:01Z"
                            },
                            {
                                "seq": 2,
                                "callId": "c-2",
                                "name": "bash",
                                "status": "failed",
                                "receiptState": "not_executed",
                                "summary": "rm -rf /",
                                "error": "permission denied"
                            }
                        ]
                    }
                ]
            }
        }"#;
        let rich: TaskEnvelope = serde_json::from_str(rich_json).unwrap();
        assert_eq!(rich.task.steps[0].tool_calls.len(), 2);
        assert_eq!(rich.task.steps[0].tool_calls[0].name, "read_file");
        assert_eq!(rich.task.steps[0].tool_calls[0].summary, "README.md");
        assert_eq!(
            rich.task.steps[0].tool_calls[1].receipt_state,
            "not_executed"
        );
        assert_eq!(rich.task.steps[0].tool_calls[1].error, "permission denied");
    }

    #[test]
    fn reads_waiting_and_paused_turns_with_frozen_participants() {
        let waiting: Turn = serde_json::from_str(
            r#"{"memberIds":["m"],"id":"r","body":"go","status":"running","planning":true,"planningSince":"2026-12-11T08:51:04Z","waitReason":"正在重连","steps":[]}"#,
        ).unwrap();
        assert_eq!(waiting.wait_reason, "正在重连");
        assert!(!waiting.planning_since.is_empty());
        let paused: Turn = serde_json::from_str(
            r#"{"memberIds":["m"],"id":"r","body":"go","status":"paused","steps":[{"memberId":"m","index":0,"attempt":1,"coordinating":true,"restartProfile":"desktop","status":"failed","error":"启动被拒绝"}]}"#,
        ).unwrap();
        assert!(!paused.planning);
        assert_eq!(paused.steps[0].restart_profile, "desktop");
        assert!(paused.steps[0].task.is_none());
    }

    #[test]
    fn parses_null_arrays_as_empty_lists() {
        let teams: Option<Vec<TeamInfo>> = serde_json::from_str("null").unwrap();
        assert!(teams.unwrap_or_default().is_empty());

        let profiles: Option<Vec<ProfileInfo>> = serde_json::from_str("null").unwrap();
        assert!(profiles.unwrap_or_default().is_empty());

        let show: TeamShowResponse = serde_json::from_str(
            r#"{"team":{"id":"t1","name":"demo"},"members":null,"jobs":null}"#,
        )
        .unwrap();
        assert!(show.members.is_empty());
        assert!(show.jobs.is_empty());

        let task_env: TaskEnvelope = serde_json::from_str(
            r#"{"schemaVersion":1,"task":{"root":"j1","waiting":null,"blocked":null,"receipts":null,"outcomes":null,"steps":null}}"#,
        )
        .unwrap();
        assert!(task_env.task.waiting.is_empty());
        assert!(task_env.task.outcomes.is_empty());
        assert!(task_env.task.steps.is_empty());

        let events_env: EventsEnvelope =
            serde_json::from_str(r#"{"schemaVersion":1,"events":null,"cursor":0}"#).unwrap();
        assert!(events_env.events.is_empty());
    }
}
