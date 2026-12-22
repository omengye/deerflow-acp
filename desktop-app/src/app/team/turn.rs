//! The desktop submits intent. Only the execution node resolves tools.
use super::client::MemberInfo;
use super::*;
use crate::i18n::label;

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(super) enum Audience {
    #[default]
    Follow,
    All,
    One(String),
}

pub(super) const DEFAULT_LOCAL_PERMISSION: &str = "allow_always";

/// Default to automatic approval only after the node has advertised support.
/// An empty member override follows a stricter node without widening it.
pub(super) fn default_member_permission(node: Option<&str>) -> &'static str {
    match node {
        Some("allow_always") => "allow_always",
        _ => "",
    }
}

pub(super) fn policy_name(policy: &str) -> &'static str {
    label(match policy {
        "implementation_review" => "deerflow.team.mode_review",
        "research_check" => "deerflow.team.mode_research",
        "two_sides" => "deerflow.team.mode_panel",
        _ => "deerflow.team.mode_free",
    })
}
pub(super) fn seat_name(seat: &str) -> &'static str {
    label(match seat {
        "lead" => "deerflow.team.lead_label",
        "reviewer" => "deerflow.team.seat_reviewer",
        _ => "deerflow.team.seat_worker",
    })
}
pub(super) fn permission_name(limit: &str) -> &'static str {
    label(match limit {
        "deny" => "deerflow.team.no_edits",
        "ask" => "deerflow.team.ask",
        "allow_always" => "deerflow.team.auto_in_scope",
        _ => "deerflow.team.inherit_choice",
    })
}
pub(super) fn ceiling(node: &str, member: &str) -> Option<&'static str> {
    match (node, member) {
        ("deny", "" | "deny" | "ask" | "allow_always") | ("ask" | "allow_always", "deny") => {
            Some("deny")
        }
        ("ask", "" | "ask" | "allow_always") | ("allow_always", "ask") => Some("ask"),
        ("allow_always", "" | "allow_always") => Some("allow_always"),
        _ => None,
    }
}

impl TeamWorkbench {
    pub(super) fn turn_policy(&self, ids: &[String]) -> &str {
        if ids.len() == 1 || self.setup.free {
            "free"
        } else {
            self.selected_team()
                .map(|t| t.completion_policy.as_str())
                .filter(|s| !s.is_empty())
                .unwrap_or("free")
        }
    }

    pub(super) fn turn_profiles(&self, ids: &[String]) -> Vec<ProfileInfo> {
        let members = self.active_members();
        self.profiles
            .iter()
            .filter(|p| {
                members
                    .iter()
                    .any(|m| ids.contains(&m.id) && m.profile == p.name)
            })
            .cloned()
            .collect()
    }

    pub(super) fn member_ceiling(&self, member: &MemberInfo) -> Option<&'static str> {
        let node = self.profiles.iter().find(|p| p.name == member.profile)?;
        ceiling(&node.permission, &member.permission)
    }

    pub(super) fn approval_label(&self, ids: &[String]) -> &'static str {
        let members = self.active_members();
        let mut limits = members
            .iter()
            .filter(|m| ids.contains(&m.id))
            .map(|m| self.member_ceiling(m));
        match limits.next() {
            Some(Some(first)) if limits.all(|l| l == Some(first)) => permission_name(first),
            _ => label("deerflow.team.approval_by_node"),
        }
    }

    pub(super) fn check_turn(&self, ids: &[String]) -> Result<(), String> {
        let missing = self.missing_slots(ids);
        if !missing.is_empty() {
            return Err(format!(
                "{} · {}",
                label("deerflow.team.missing_slots"),
                missing.join(", ")
            ));
        }
        let members = self.active_members();
        for id in ids {
            let Some(m) = members.iter().find(|m| &m.id == id) else {
                return Err(label("deerflow.team.member_changed").into());
            };
            if m.role.is_empty() && m.permission != "deny" {
                return Err(format!(
                    "{} · {}",
                    m.name,
                    label("deerflow.team.choose_role")
                ));
            }
            if !self
                .profiles
                .iter()
                .any(|p| p.name == m.profile && !p.connection_revision.is_empty())
            {
                return Err(label("deerflow.team.member_changed").into());
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn approval_follows_node_without_widening_existing_limits() {
        assert_eq!(ceiling("allow_always", ""), Some("allow_always"));
        assert_eq!(ceiling("allow_always", "ask"), Some("ask"));
        assert_eq!(ceiling("ask", "allow_always"), Some("ask"));
        assert_eq!(ceiling("deny", "allow_always"), Some("deny"));
        assert_eq!(ceiling("unknown", ""), None);
    }
}
