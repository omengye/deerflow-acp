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

// This is a ceiling. A new thread still starts in Auto.
pub(super) const DEFAULT_LOCAL_PERMISSION: &str = "full_access";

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
pub(super) fn ceiling(node: &str, member: &str) -> Option<&'static str> {
    const CAPS: [&str; 4] = ["deny", "ask", "auto", "full_access"];
    let rank = |cap: &str| CAPS.iter().position(|v| *v == cap);
    let node = rank(node)?;
    let cap = if member.is_empty() {
        node
    } else {
        node.min(rank(member)?)
    };
    Some(CAPS[cap])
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

    pub(super) fn approval_mode(&self) -> RuntimeMode {
        self.work
            .approval
            .or_else(|| {
                self.work
                    .timeline
                    .last()
                    .and_then(|turn| RuntimeMode::from_deerflow_approval(&turn.approval))
            })
            .unwrap_or(self.default_approval)
    }

    pub(super) fn approval_label(&self, ids: &[String]) -> String {
        let selected = self.approval_mode();
        let requested = selected.deerflow_approval().unwrap_or("auto");
        let mut values = self
            .active_members()
            .into_iter()
            .filter(|m| ids.contains(&m.id))
            .filter_map(|m| self.member_ceiling(&m))
            .filter(|cap| *cap != "deny")
            .filter_map(|cap| ceiling(cap, requested));
        let label = crate::app::deerflow_approval::mode_label(selected);
        match values.next() {
            Some(first) if values.any(|v| v != first) => format!(
                "{} · {}",
                label,
                crate::i18n::label("deerflow.team.approval_by_node")
            ),
            Some("ask") if requested != "ask" => format!("{label} → Ask"),
            Some("auto") if requested == "full_access" => format!("{label} → Auto"),
            _ => label.to_owned(),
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
        assert_eq!(ceiling("full_access", ""), Some("full_access"));
        assert_eq!(ceiling("full_access", "ask"), Some("ask"));
        assert_eq!(ceiling("ask", "full_access"), Some("ask"));
        assert_eq!(ceiling("deny", "full_access"), Some("deny"));
        assert_eq!(ceiling("auto", "full_access"), Some("auto"));
        assert_eq!(ceiling("full_access", "auto"), Some("auto"));
        assert_eq!(ceiling("auto", "ask"), Some("ask"));
        assert_eq!(ceiling("unknown", ""), None);
        assert_eq!(ceiling("auto", "unknown"), None);
    }
}
