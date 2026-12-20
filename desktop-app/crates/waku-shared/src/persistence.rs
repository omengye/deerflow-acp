//! State shared by desktop and daemon storage. File access and platform-specific
//! preferences remain local to each store.

use serde::{Deserialize, Serialize};
use std::collections::HashSet;
use uuid::Uuid;
use waku_protocol::computer_use::ComputerAppGrant;
use waku_protocol::model::{AgentSession, Checkpoint, ProviderKind};

pub const STATE_VERSION: u32 = 5;
pub const APP_STATE_VERSION: u32 = 1;
pub const DEFAULT_SIDEBAR_WIDTH: f32 = 252.0;
pub const DEFAULT_RIGHT_PANEL_WIDTH: f32 = 460.0;

pub fn default_sidebar_visibility() -> bool {
    true
}

pub fn default_right_panel_visibility() -> bool {
    false
}

pub fn default_computer_use_enabled() -> bool {
    false
}

pub fn default_provider() -> ProviderKind {
    ProviderKind::DeerFlow
}

pub fn default_sidebar_width() -> f32 {
    DEFAULT_SIDEBAR_WIDTH
}

pub fn default_right_panel_width() -> f32 {
    DEFAULT_RIGHT_PANEL_WIDTH
}

/// Explicit trait choices remembered for one provider model.
///
/// Reasoning effort and service tier are model capabilities, so their option
/// ids must not leak into another provider merely because that provider uses
/// the same strings. Keeping the key beside the values lets the model picker
/// restore them when the user returns to the model that owns them.
#[derive(Clone, Debug, Deserialize, Eq, PartialEq, Serialize)]
pub struct RememberedModelTraits {
    provider: ProviderKind,
    model: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    reasoning_effort: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    service_tier: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    context_window: Option<String>,
}

impl RememberedModelTraits {
    pub fn remember(
        entries: &mut Vec<Self>,
        provider: ProviderKind,
        model: &str,
        reasoning_effort: Option<String>,
        service_tier: Option<String>,
        context_window: Option<String>,
    ) {
        let existing = entries
            .iter()
            .position(|traits| traits.provider == provider && traits.model == model);
        if reasoning_effort.is_none() && service_tier.is_none() && context_window.is_none() {
            if let Some(index) = existing {
                entries.remove(index);
            }
            return;
        }
        if let Some(index) = existing {
            let traits = &mut entries[index];
            traits.reasoning_effort = reasoning_effort;
            traits.service_tier = service_tier;
            traits.context_window = context_window;
        } else {
            entries.push(RememberedModelTraits {
                provider,
                model: model.to_owned(),
                reasoning_effort,
                service_tier,
                context_window,
            });
        }
    }

    pub fn for_model(
        entries: &[Self],
        provider: ProviderKind,
        model: &str,
    ) -> (Option<String>, Option<String>, Option<String>) {
        entries
            .iter()
            .find(|traits| traits.provider == provider && traits.model == model)
            .map(|traits| {
                (
                    traits.reasoning_effort.clone(),
                    traits.service_tier.clone(),
                    traits.context_window.clone(),
                )
            })
            .unwrap_or_default()
    }
}

/// These keys have always lived at the top level of state.json. Both stores
/// flatten this group so their private settings remain independent.
#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct ModelSelection {
    #[serde(default = "default_provider")]
    pub last_provider: ProviderKind,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_reasoning_effort: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_service_tier: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_context_window: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub remembered_model_traits: Vec<RememberedModelTraits>,
}

impl ModelSelection {
    pub fn available(mut self) -> Self {
        if !self.last_provider.is_available() {
            self.last_provider = ProviderKind::DeerFlow;
            self.last_model = None;
            self.last_reasoning_effort = None;
            self.last_service_tier = None;
            self.last_context_window = None;
        }
        self.remembered_model_traits
            .retain(|entry| entry.provider.is_available());
        self
    }
}

pub fn migrate_sessions(sessions: &mut [AgentSession], dirty_sessions: &mut HashSet<Uuid>) {
    for session in sessions {
        let checkpoint_totals_current = session.turns.iter().all(|turn| {
            turn.checkpoint
                .as_ref()
                .is_none_or(Checkpoint::totals_are_current)
        });
        let before = (
            session.turns.len(),
            session.last_reply_at,
            session.provider_cursor.is_some(),
        );
        session.migrate_legacy_state();
        session.backfill_last_reply_at();
        // Migration rewrote this session, so the stored row is stale.
        if !checkpoint_totals_current
            || before
                != (
                    session.turns.len(),
                    session.last_reply_at,
                    session.provider_cursor.is_some(),
                )
        {
            dirty_sessions.insert(session.id);
        }
    }
}

pub fn persistable_selection(selected: Option<Uuid>, sessions: &[AgentSession]) -> Option<Uuid> {
    selected.filter(|selected| {
        sessions
            .iter()
            .any(|session| session.id == *selected && session.has_started())
    })
}

pub fn backfill_selection(
    selected: Option<Uuid>,
    sessions: &[AgentSession],
    model: &mut Option<String>,
    reasoning: &mut Option<String>,
    tier: &mut Option<String>,
    context: &mut Option<String>,
) {
    let Some(session) = selected.and_then(|id| sessions.iter().find(|s| s.id == id)) else {
        return;
    };
    for (slot, value) in [
        (model, &session.model),
        (reasoning, &session.reasoning_effort),
        (tier, &session.service_tier),
        (context, &session.context_window),
    ] {
        if slot.is_none() {
            slot.clone_from(value);
        }
    }
}

pub fn normalize_computer_app_grants(grants: &mut Vec<ComputerAppGrant>) {
    let mut seen_bundle_ids = HashSet::new();
    grants.retain(|grant| {
        !grant.bundle_id.trim().is_empty() && seen_bundle_ids.insert(grant.bundle_id.clone())
    });
}
