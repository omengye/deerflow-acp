//! Publication feedback is independent of transport success and approval intent.
use serde_json::{Value, json};

pub(super) fn notice(proposal: &Value) -> &'static str {
    match proposal["publication"]["state"].as_str() {
        Some("published") => crate::i18n::label("deerflow.publication.installed"),
        Some("approved_pending") => crate::i18n::label("deerflow.publication.pending"),
        Some("needs_reconciliation" | "publishing") => {
            crate::i18n::label("deerflow.publication.recover")
        }
        Some("blocked") => match proposal["publication"]["error_code"].as_str() {
            Some("target_content_differs") => crate::i18n::label("deerflow.publication.conflict"),
            Some("base_changed") => crate::i18n::label("deerflow.publication.changed"),
            _ => crate::i18n::label("deerflow.publication.blocked"),
        },
        _ if proposal["status"] == "published" => {
            crate::i18n::label("deerflow.publication.published")
        }
        _ => crate::i18n::label("deerflow.publication.unconfirmed"),
    }
}

pub(super) fn retry_request(proposal: &Value) -> Option<Value> {
    if proposal["publication"]["retryable"] != true {
        return None;
    }
    let review = &proposal["approval"]["review"];
    let state = review["ExpectedStateVersion"].as_u64().filter(|v| *v > 0)?;
    Some(
        json!({"operation":"proposal.publish_retry", "proposal_id":proposal["id"],
        "expected_approval_version":state}),
    )
}

pub(super) fn can_review_source(proposal: &Value) -> bool {
    proposal["content_expired"] != true
        && proposal["origin"] != "automatic"
        && proposal["action"] == "create"
        && matches!(
            proposal["status"].as_str(),
            Some("stale" | "failed" | "rejected")
        )
        && proposal["file_publication_pending"] != true
}

pub(super) fn source_confirmation(proposal: &Value, request: &Value) -> bool {
    can_review_source(proposal)
        && request["operation"] == "proposal.source_review"
        && proposal["id"].as_str().is_some_and(|id| !id.is_empty())
        && request["proposal_id"] == proposal["id"]
        && request["expected_state_version"] == proposal["state_version"]
}

pub(super) fn review_actions(proposal: &Value) -> (bool, bool) {
    if proposal["content_expired"] == true {
        return (false, false);
    }
    if proposal["origin"] == "automatic" || proposal["publication_policy"] == "security_only" {
        return (
            false,
            matches!(
                proposal["status"].as_str(),
                Some("pending_review" | "validating")
            ),
        );
    }
    if !proposal["approval"].is_null() {
        return (false, false);
    }
    match proposal["status"].as_str() {
        Some("pending_review") => (true, true),
        Some("validating") => (false, true),
        _ => (false, false),
    }
}

pub(super) struct ApprovalAction {
    pub(super) label: &'static str,
    pub(super) warning: Option<&'static str>,
    pub(super) request: Value,
}

// Unexecuted scripts and automatic candidates have no manual publication path.
pub(super) fn approval_action(proposal: &Value) -> Option<ApprovalAction> {
    if !review_actions(proposal).0 || proposal["script_review_required"] == true {
        return None;
    }
    let id = proposal["id"].as_str().filter(|id| !id.is_empty())?;
    let state = proposal["state_version"].as_u64().filter(|v| *v > 0)?;
    // New-skill proposals have an explicit null base in the host projection.
    let base = proposal.get("base_sha256")?;
    if !base.is_null()
        && !base
            .as_str()
            .is_some_and(|base| base.is_empty() || super::skills_contract::digest(base))
    {
        return None;
    }
    let action = ApprovalAction {
        label: crate::i18n::label("deerflow.publication.confirm"),
        warning: None,
        request: json!({"operation":"proposal.approve","proposal_id":id,
            "expected_base_sha256":base,"expected_state_version":state}),
    };
    Some(action)
}

pub(super) fn review_hint(proposal: &Value) -> &'static str {
    if proposal["content_expired"] == true {
        return crate::i18n::label("deerflow.publication.expired");
    }
    if proposal["publication_policy"] == "security_only" {
        return crate::i18n::label("deerflow.publication.automatic");
    }
    if proposal["origin"] == "automatic" {
        return crate::i18n::label("deerflow.publication.managed");
    }
    if !proposal["approval"].is_null() {
        return notice(proposal);
    }
    match proposal["status"].as_str() {
        Some("stale") => crate::i18n::label("deerflow.publication.obsolete"),
        Some("failed") => crate::i18n::label("deerflow.publication.failed"),
        Some("rejected") => crate::i18n::label("deerflow.publication.rejected"),
        Some("validating") => crate::i18n::label("deerflow.publication.checking"),
        Some("pending_review") => crate::i18n::label("deerflow.publication.ready"),
        Some("published") => crate::i18n::label("deerflow.publication.done"),
        _ => crate::i18n::label("deerflow.publication.verify"),
    }
}

pub(super) fn source_review_error(code: &str) -> &'static str {
    match code {
        "source_credentials_require_local_handling" => {
            crate::i18n::label("deerflow.publication.credentials")
        }
        "source_invalid_or_unavailable" | "source_unavailable" => {
            crate::i18n::label("deerflow.publication.invalid_source")
        }
        "source_changed_while_reading" => crate::i18n::label("deerflow.publication.source_changed"),
        "conflict" | "permission_denied" | "not_found" => {
            crate::i18n::label("deerflow.publication.unknown")
        }
        _ => crate::i18n::label("deerflow.publication.error"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn publication_cannot_bypass_script_execution_or_automatic_validation() {
        let mut proposal = json!({"id":"p_reviewed","status":"pending_review",
            "state_version":2,"base_sha256":null,"script_review_required":false});
        let ordinary = approval_action(&proposal).unwrap();
        assert_eq!(ordinary.label, "Confirm publication");
        assert!(ordinary.warning.is_none());
        assert_eq!(
            ordinary.request,
            json!({"operation":"proposal.approve",
                "proposal_id":"p_reviewed","expected_state_version":2,"expected_base_sha256":null})
        );

        proposal["script_review_required"] = json!(true);
        proposal["base_sha256"] = json!("a".repeat(64));
        assert!(approval_action(&proposal).is_none());
        proposal["script_review_required"] = json!(false);
        proposal["publication_policy"] = json!("security_only");
        assert!(approval_action(&proposal).is_none());
        assert_eq!(review_actions(&proposal), (false, true));
        proposal["publication_policy"] = Value::Null;
        proposal["origin"] = json!("automatic");
        assert!(approval_action(&proposal).is_none());
        proposal["origin"] = json!("manual_agent");
        proposal["content_expired"] = json!(true);
        assert!(approval_action(&proposal).is_none());
    }

    #[test]
    fn publication_action_requires_a_complete_unapproved_pending_candidate() {
        let proposal = json!({"id":"p_one","status":"pending_review",
            "state_version":2,"base_sha256":"","script_review_required":true});
        for (field, value) in [
            ("id", json!("")),
            ("id", Value::Null),
            ("state_version", json!(0)),
            ("state_version", Value::Null),
            ("base_sha256", json!(false)),
            ("base_sha256", json!("invalid")),
            ("approval", json!({"review":{"ExpectedStateVersion":2}})),
        ] {
            let mut invalid = proposal.clone();
            invalid[field] = value;
            assert!(approval_action(&invalid).is_none(), "{field}");
        }
        let mut incomplete = proposal.clone();
        incomplete.as_object_mut().unwrap().remove("base_sha256");
        assert!(approval_action(&incomplete).is_none());
        for status in [
            "stale",
            "failed",
            "rejected",
            "validating",
            "published",
            "publishing",
        ] {
            let mut invalid = proposal.clone();
            invalid["status"] = json!(status);
            assert!(approval_action(&invalid).is_none(), "{status}");
        }
    }

    #[test]
    fn approved_is_not_published_and_retry_keeps_original_review() {
        let mut proposal = json!({"id":"p_one","status":"publishing","state_version":3,
            "approval":{"review":{"ExpectedStateVersion":2,"Actor":"desktop","Note":"checked"}},
            "publication":{"state":"needs_reconciliation","retryable":true}});
        assert_eq!(
            notice(&proposal),
            crate::i18n::label("deerflow.publication.recover")
        );
        let mut pending = proposal.clone();
        pending["publication"]["state"] = json!("approved_pending");
        assert_eq!(
            notice(&pending),
            crate::i18n::label("deerflow.publication.pending")
        );
        let retry = retry_request(&proposal).unwrap();
        assert_eq!(retry["operation"], "proposal.publish_retry");
        assert_eq!(retry["expected_approval_version"], 2);
        assert!(retry.get("note").is_none());
        proposal["approval"]["review"]["Actor"] = json!("auto_patch");
        assert_eq!(retry_request(&proposal).unwrap(), retry);
        proposal["publication"] =
            json!({"state":"blocked","error_code":"target_content_differs","retryable":false});
        assert!(notice(&proposal).contains("different or extra files"));
        assert!(retry_request(&proposal).is_none());
        proposal["action"] = json!("create");
        assert!(!can_review_source(&proposal));
        proposal["status"] = json!("stale");
        assert!(can_review_source(&proposal));
    }

    #[test]
    fn source_confirmation_belongs_beside_the_exact_old_proposal() {
        let mut old = json!({"id":"p_old","action":"create","status":"stale","state_version":3});
        let request = json!({"operation":"proposal.source_review","proposal_id":"p_old","expected_state_version":3});
        assert!(source_confirmation(&old, &request));
        assert_eq!(review_actions(&old), (false, false));
        assert!(review_hint(&old).contains("obsolete proposal"));
        old["state_version"] = json!(4);
        assert!(!source_confirmation(&old, &request));
        old["id"] = json!("p_new");
        old["status"] = json!("validating");
        assert!(!source_confirmation(&old, &request));
        assert_eq!(review_actions(&old), (false, true));
        old["status"] = json!("pending_review");
        assert_eq!(review_actions(&old), (true, true));
        old["approval"] = json!({"review":{"ExpectedStateVersion":4}});
        assert_eq!(review_actions(&old), (false, false));
    }
}
