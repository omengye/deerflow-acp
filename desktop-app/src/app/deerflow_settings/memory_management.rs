use serde_json::{Value, json};

pub(super) fn envelope(client: waku_client::DaemonClient, request: Value) -> anyhow::Result<Value> {
    match client.request(
        uuid::Uuid::nil(),
        uuid::Uuid::nil(),
        waku_client::Command::DeerFlow {
            operation: "manage-envelope".into(),
            input: request,
        },
    )? {
        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
        _ => anyhow::bail!(crate::i18n::label("deerflow.memory.invalid_response")),
    }
}

pub(super) fn source_label(source: &Value) -> &str {
    let policy = source["policy"].as_str().unwrap_or_default();
    match (source["kind"].as_str(), policy) {
        (Some("model"), _) => crate::i18n::label("deerflow.memory.extracted"),
        (_, policy) if policy.contains("legacy") => crate::i18n::label("deerflow.memory.legacy"),
        (_, policy)
            if policy.contains("explicit")
                && source["run_id"].as_str().is_some_and(|id| !id.is_empty()) =>
        {
            crate::i18n::label("deerflow.memory.chat_saved")
        }
        (Some("operator"), _) => crate::i18n::label("deerflow.memory.user"),
        (Some(other), _) => other,
        _ => crate::i18n::label("deerflow.memory.no_source"),
    }
}

pub(super) const FORGET_NOTICE: &str =
    "deerflow.memory.forget_hint";

pub(super) fn scope_label(scope: &str) -> &str {
    match scope {
        "global" => crate::i18n::label("deerflow.history.global"),
        "workspace" => crate::i18n::label("deerflow.memory.project"),
        "session" => crate::i18n::label("deerflow.history.chat_scope"),
        "user" => crate::i18n::label("deerflow.memory.legacy_user"),
        _ => scope,
    }
}

pub(super) fn get_request(scope: &str, session: Option<&str>) -> Option<Value> {
    let mut request = json!({"operation":"memory.get", "scope":scope});
    match scope {
        "global" => {}
        "workspace" | "session" | "user" => {
            request["session_id"] = Value::from(session.filter(|id| !id.is_empty())?);
        }
        _ => return None,
    }
    Some(request)
}

pub(super) fn mutation_request(
    operation: &str,
    scope: &str,
    session: Option<&str>,
    fact: &str,
    revision: i64,
) -> Option<Value> {
    if revision < 1
        || fact.is_empty()
        || !matches!(operation, "memory.delete" | "memory.promote")
        || (operation == "memory.promote" && scope == "global")
    {
        return None;
    }
    let mut request = get_request(scope, session)?;
    request["operation"] = Value::from(operation);
    request["fact_id"] = Value::from(fact);
    request["expected_revision"] = Value::from(revision);
    Some(request)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn memory_management_scope_and_reviewed_revision() {
        let global = get_request("global", Some("old-session")).unwrap();
        assert!(global.get("session_id").is_none());
        assert!(get_request("workspace", None).is_none());
        let promote = mutation_request("memory.promote", "workspace", Some("s1"), "f1", 3).unwrap();
        assert_eq!(promote["session_id"], "s1");
        assert_eq!(promote["scope"], "workspace");
        assert_eq!(promote["expected_revision"], 3);
        assert!(mutation_request("memory.promote", "global", None, "f1", 3).is_none());
        assert!(mutation_request("memory.delete", "global", None, "f1", 0).is_none());
        let delete = mutation_request("memory.delete", "global", None, "f1", 3).unwrap();
        assert!(delete.get("session_id").is_none());
    }
}
