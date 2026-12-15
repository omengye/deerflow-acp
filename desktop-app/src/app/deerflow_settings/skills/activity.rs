//! One generation job follows a change from creation through publication.
use super::*;
use crate::i18n::label;

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub(super) enum Phase {
    Generating,
    Reviewing,
    Publishing,
    Retrying,
    Waiting,
    Published,
    Rejected,
    Failed,
    Superseded,
    Cancelled,
}

impl Phase {
    pub(super) fn group(self) -> &'static str {
        match self {
            Self::Generating
            | Self::Reviewing
            | Self::Publishing
            | Self::Retrying
            | Self::Waiting => "active",
            Self::Published => "published",
            Self::Rejected | Self::Failed | Self::Superseded | Self::Cancelled => "unpublished",
        }
    }

    pub(super) fn title(self) -> &'static str {
        label(match self {
            Self::Generating => "deerflow.activity.generating",
            Self::Reviewing => "deerflow.skill_center.reviewing",
            Self::Publishing => "deerflow.activity.publishing",
            Self::Retrying => "deerflow.activity.retrying",
            Self::Waiting => "deerflow.activity.waiting",
            Self::Published => "deerflow.skill_center.published",
            Self::Rejected => "deerflow.activity.rejected",
            Self::Failed => "deerflow.activity.failed",
            Self::Superseded => "deerflow.activity.superseded",
            Self::Cancelled => "deerflow.activity.cancelled",
        })
    }
}

#[derive(Deserialize)]
pub(super) struct Change {
    pub(super) id: String,
    pub(super) target: Target,
    pub(super) phase: Phase,
    pub(super) create: bool,
    pub(super) summary: String,
    pub(super) updated_at: chrono::DateTime<chrono::FixedOffset>,
    state_version: u64,
    can_cancel: bool,
    pub(super) current_exists: bool,
    #[serde(default)]
    error_code: String,
    #[serde(default)]
    security: String,
    #[serde(default)]
    pub(super) diff: String,
}

impl Change {
    fn validate(&self) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.id.starts_with("smj_")
                && self.id.len() <= 128
                && self.state_version > 0
                && self.state_version <= i64::MAX as u64
                && !self.target.name.is_empty()
                && !self.target.source_id.is_empty()
                && digest(&self.target.source_identity)
                && matches!(self.target.scope.as_str(), "workspace" | "global")
                && (self.target.scope != "workspace" || !self.target.workspace.is_empty())
                && self.summary.len() <= 4000
                && self.diff.len() <= 2 << 20
                && (!self.can_cancel || self.phase.group() == "active"),
            label("deerflow.skill_center.candidate_invalid")
        );
        Ok(())
    }

    pub(super) fn action(&self) -> &'static str {
        if self.create {
            label("deerflow.activity.create")
        } else {
            label("deerflow.activity.update")
        }
    }

    pub(super) fn cancel(&self) -> Option<Value> {
        self.can_cancel.then(|| json!({
            "operation":"skill.generation.cancel", "job_id":self.id, "expected_state_version":self.state_version
        }))
    }

    pub(super) fn outcome(&self) -> &'static str {
        label(match self.phase {
            Phase::Published => "deerflow.activity.success",
            Phase::Rejected => "deerflow.activity.unsafe",
            Phase::Superseded => "deerflow.activity.conflict",
            Phase::Cancelled => "deerflow.activity.stopped",
            Phase::Failed => match self.error_code.as_str() {
                "base_changed" | "evidence_changed" | "target_content_differs" => {
                    "deerflow.activity.conflict"
                }
                "source_unavailable"
                | "source_changed"
                | "source_invalid_or_unavailable"
                | "permission_denied"
                | "source_not_authorized" => "deerflow.activity.source_error",
                "model_failed" | "review_runtime_unavailable" | "configuration_changed" => {
                    "deerflow.activity.model_error"
                }
                _ if self.security == "passed" => "deerflow.activity.publish_error",
                _ => "deerflow.activity.failure",
            },
            Phase::Retrying => "deerflow.activity.retry_hint",
            Phase::Publishing => "deerflow.activity.publishing_hint",
            Phase::Waiting => "deerflow.activity.wait_hint",
            _ => "deerflow.activity.automatic",
        })
    }

    pub(super) fn security_result(&self) -> Option<&'static str> {
        match self.security.as_str() {
            "passed" => Some(label("deerflow.activity.safe")),
            "failed" => Some(label("deerflow.activity.rejected")),
            _ => None,
        }
    }
}

#[derive(Deserialize)]
struct Page {
    items: Vec<Change>,
    #[serde(default)]
    next_cursor: String,
}

#[derive(Default)]
pub(super) struct ActivityBrowser {
    pub(super) epoch: u64,
    pub(super) items: Option<Vec<Change>>,
    pub(super) detail: Option<Change>,
    pub(super) nav: PageNav,
}

impl ActivityBrowser {
    pub(super) fn clear(&mut self) {
        self.epoch = self.epoch.wrapping_add(1);
        self.items = None;
        self.detail = None;
    }

    pub(super) fn first_page(&self) -> Value {
        let mut query = self.nav.current_request().unwrap_or_else(|| {
            json!({
                "operation":"skill.activity.list", "limit":PAGE_SIZE
            })
        });
        query.as_object_mut().unwrap().remove("cursor");
        query
    }

    pub(super) fn accept(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        if request["operation"] == "skill.activity.get" {
            let detail: Change = serde_json::from_value(data)?;
            detail.validate()?;
            anyhow::ensure!(
                request["job_id"] == detail.id
                    && self.items.as_ref().is_some_and(|items| items
                        .iter()
                        .any(|row| row.id == detail.id
                            && row.target == detail.target
                            && row.state_version <= detail.state_version)),
                label("deerflow.skill_center.source_mismatch")
            );
            self.detail = Some(detail);
            return Ok(());
        }
        let page: Page = serde_json::from_value(data)?;
        anyhow::ensure!(
            page.items.len() <= PAGE_SIZE,
            label("deerflow.skill_center.page_limit")
        );
        let mut seen = std::collections::HashSet::new();
        for row in &page.items {
            row.validate()?;
            anyhow::ensure!(
                row.diff.is_empty()
                    && seen.insert(&row.id)
                    && request["status"]
                        .as_str()
                        .is_none_or(|s| s == row.phase.group())
                    && request["source_id"]
                        .as_str()
                        .is_none_or(|s| s == row.target.source_id)
                    && request["name"]
                        .as_str()
                        .is_none_or(|s| s == row.target.name),
                label("deerflow.skill_center.candidate_invalid")
            );
        }
        self.nav.accept(request, &page.next_cursor, "cursor")?;
        self.epoch = self.epoch.wrapping_add(1);
        self.items = Some(page.items);
        self.detail = None;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn change(phase: &str) -> Value {
        json!({"id":"smj_one","phase":phase,"state_version":3, "create":false, "can_cancel":false, "current_exists":true,
            "summary":"Check slow queries","updated_at":"2026-12-15T08:30:05Z",
            "target":{"name":"db","source_id":"project","scope":"global","source_identity":"a".repeat(64)}})
    }

    #[test]
    fn active_and_terminal_changes_have_distinct_filters() {
        for (status, phases) in [
            (
                "active",
                &[
                    "generating",
                    "reviewing",
                    "publishing",
                    "retrying",
                    "waiting",
                ][..],
            ),
            (
                "unpublished",
                &["rejected", "failed", "superseded", "cancelled"][..],
            ),
            ("published", &["published"][..]),
        ] {
            for phase in phases {
                let mut list = ActivityBrowser::default();
                let query = json!({"operation":"skill.activity.list","status":status,"name_contains":"db","limit":20});
                list.accept(
                    &query,
                    json!({"items":[change(phase)],"next_cursor":"second"}),
                )
                .unwrap();
                let next = list.nav.request(true).unwrap();
                assert_eq!(next["name_contains"], "db");
                list.accept(&next, json!({"items":[]})).unwrap();
                assert_eq!(list.nav.request(false), Some(query.clone()));
                assert_eq!(list.first_page(), query);
                assert!(!Phase::Retrying.title().is_empty());
            }
        }
    }

    #[test]
    fn change_details_and_cancellation_are_bound_to_the_selected_job() {
        let mut list = ActivityBrowser::default();
        let mut row = change("reviewing");
        row["can_cancel"] = json!(true);
        list.accept(&list.first_page(), json!({"items":[row]}))
            .unwrap();
        let request = json!({"operation":"skill.activity.get","job_id":"smj_one"});
        list.accept(&request, row.clone()).unwrap();
        let cancel = list.detail.as_ref().unwrap().cancel().unwrap();
        assert_eq!(cancel["job_id"], "smj_one");
        assert_eq!(cancel["expected_state_version"], 3);
        for (field, value) in [
            ("state_version", json!(1)),
            ("id", json!("smj_other")),
            ("phase", json!("published")),
        ] {
            let mut altered = row.clone();
            altered[field] = value;
            assert!(list.accept(&request, altered).is_err());
        }
        row["target"]["source_id"] = json!("another");
        assert!(list.accept(&request, row.clone()).is_err());
        assert!(
            list.accept(&list.first_page(), json!({"items":[row,row]}))
                .is_err()
        );
        list.clear();
        assert!(list.detail.is_none());
        assert!(list.accept(&request, change("published")).is_err());
    }
}
