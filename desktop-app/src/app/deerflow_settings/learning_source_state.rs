//! Read-only, cited source inspection. No model work or publication authority.
use super::{SkillRef, identity, named_digest, text, validate_experience_policy, version};
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashSet;

pub(super) struct SourceSelection {
    pub(super) kind: &'static str,
    pub(super) id: String,
    pub(super) revision: u64,
    pub(super) members: Vec<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Reference {
    id: String,
    run_id: String,
    #[serde(default)]
    input_id: String,
    #[serde(default)]
    sequence: u64,
    #[serde(default)]
    tool_call_id: String,
    #[serde(default)]
    version: u64,
    kind: String,
    #[serde(default)]
    state: String,
    #[serde(default)]
    text: String,
    #[serde(default)]
    tool_name: String,
    #[serde(default)]
    failure_code: String,
    skill: Option<SkillRef>,
    #[serde(default)]
    path: String,
    #[serde(default)]
    sha256: String,
    #[serde(default)]
    truncated: bool,
    #[serde(default)]
    role_id: String,
}

impl Reference {
    fn detail(&self) -> anyhow::Result<String> {
        anyhow::ensure!(
            text(&self.id, 2048, true)
                && identity(&self.run_id)
                && self.sequence < i64::MAX as u64
                && self.version < i64::MAX as u64
                && text(&self.text, 8192, false)
                && text(&self.input_id, 256, false)
                && text(&self.tool_call_id, 256, false)
                && text(&self.tool_name, 256, false)
                && text(&self.failure_code, 128, false)
                && text(&self.path, 32768, false)
                && text(&self.role_id, 256, false),
            crate::i18n::label("deerflow.learning_source.limits")
        );
        let label = match self.kind.as_str() {
            "user" => {
                anyhow::ensure!(
                    identity(&self.input_id)
                        && self.id == format!("input/{}", self.input_id)
                        && version(self.sequence)
                        && self.tool_call_id.is_empty()
                        && self.state.is_empty()
                        && self.skill.is_none(),
                    crate::i18n::label("deerflow.learning_source.user_mismatch")
                );
                crate::i18n::label("deerflow.learning_source.user").to_owned()
            }
            "assistant" => {
                anyhow::ensure!(
                    version(self.sequence)
                        && self.id == format!("event/{}", self.sequence)
                        && self.input_id.is_empty()
                        && self.tool_call_id.is_empty()
                        && self.state.is_empty()
                        && self.skill.is_none(),
                    crate::i18n::label("deerflow.learning_source.agent_mismatch")
                );
                crate::i18n::label("deerflow.learning_source.answer").to_owned()
            }
            "tool_observation" => {
                anyhow::ensure!(
                    identity(&self.tool_call_id)
                        && identity(&self.tool_name)
                        && self.id == format!("receipt/{}/{}", self.run_id, self.tool_call_id)
                        && version(self.version)
                        && matches!(
                            self.state.as_str(),
                            "completed" | "failed" | "not_executed" | "no_effect"
                        )
                        && !matches!(
                            self.tool_name.as_str(),
                            "skill_manage" | "task" | "background_agent"
                        )
                        && self.input_id.is_empty()
                        && self.skill.is_none(),
                    crate::i18n::label("deerflow.learning_source.receipt_invalid")
                );
                let local = matches!(
                    self.tool_name.as_str(),
                    "ls" | "read_file"
                        | "list_directory"
                        | "search_files"
                        | "write_file"
                        | "edit_file"
                        | "str_replace"
                        | "glob"
                        | "grep"
                        | "delete_path"
                        | "move_path"
                        | "bash"
                );
                anyhow::ensure!(
                    local || self.text.starts_with("Argument shape: "),
                    crate::i18n::label("deerflow.learning_source.external_body")
                );
                tr!(
                    "deerflow.learning_source.receipt",
                    tool = self.tool_name,
                    status = self.state,
                    version = self.version,
                    detail = if local {
                        crate::i18n::label("deerflow.learning_source.local")
                    } else {
                        crate::i18n::label("deerflow.learning_source.external")
                    },
                    error = self.failure_code
                )
            }
            "skill_read" => {
                let skill = self.skill.as_ref().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label(
                        "deerflow.learning_source.missing_version"
                    ))
                })?;
                anyhow::ensure!(
                    skill.validate(),
                    crate::i18n::label("deerflow.learning_source.invalid_version")
                );
                anyhow::ensure!(
                    self.id
                        .strip_prefix("skill_read/")
                        .is_some_and(|id| { id.parse::<u64>().is_ok_and(version) })
                        && self.text.is_empty()
                        && self.state.is_empty()
                        && self.tool_call_id.is_empty()
                        && self.input_id.is_empty()
                        && identity(&self.path)
                        && super::digest(&self.sha256),
                    crate::i18n::label("deerflow.learning_source.read_mismatch")
                );
                tr!(
                    "deerflow.learning_source.read",
                    skill = skill.detail(),
                    file = self.path,
                    digest = self.sha256,
                    role = self.role_id
                )
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.learning_source.unsupported")),
        };
        Ok(tr!(
            "deerflow.learning_source.reference",
            label = label,
            reference = self.id,
            run = self.run_id,
            details = if self.truncated {
                crate::i18n::label("deerflow.learning_source.truncated")
            } else {
                crate::i18n::label("deerflow.learning_source.partial")
            },
            scope = self.text
        ))
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct SourceDetail {
    session_id: String,
    source: Value,
    source_session_id: String,
    episode_id: String,
    consent_epoch: u64,
    extraction_id: String,
    input_sha256: String,
    result_sha256: String,
    policy_version: String,
    external_context_policy: String,
    source_state: String,
    quality: String,
    references: Vec<Reference>,
}

impl SourceDetail {
    pub(super) fn detail(&self, request: &Value) -> anyhow::Result<String> {
        validate_experience_policy(&self.policy_version)?;
        anyhow::ensure!(
            request["session_id"] == self.session_id
                && request["source"] == self.source
                && identity(&self.source_session_id)
                && (self.source["scope"] == "workspace"
                    || self.source_session_id == self.session_id)
                && identity(&self.episode_id)
                && self.episode_id.starts_with("lep_")
                && version(self.consent_epoch)
                && named_digest(&self.extraction_id, "lex_")
                && super::digest(&self.input_sha256)
                && super::digest(&self.result_sha256)
                && self.external_context_policy == "hints_only"
                && self.source_state == "checked_at_read"
                && self.quality == "unassessed"
                && (1..=32).contains(&self.references.len())
                && self
                    .references
                    .iter()
                    .map(|r| &r.id)
                    .collect::<HashSet<_>>()
                    .len()
                    == self.references.len(),
            crate::i18n::label("deerflow.learning_source.mismatch")
        );
        let refs = self
            .references
            .iter()
            .map(Reference::detail)
            .collect::<anyhow::Result<Vec<_>>>()?
            .join("\n\n");
        Ok(tr!(
            "deerflow.learning_source.details",
            session = self.source_session_id,
            episode = self.episode_id,
            version = self.consent_epoch,
            experience = self.source["experience_id"].as_str().unwrap_or(""),
            extraction = self.extraction_id,
            input = self.input_sha256,
            result = self.result_sha256,
            refs = refs
        ))
    }
}
