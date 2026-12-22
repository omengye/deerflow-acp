//! A profile owns the working directory. Grants stay relative to the pinned
//! profile and are resolved for each new turn, never saved on the node.
use super::*;
use crate::i18n::label;
use std::path::{Path, PathBuf};

pub(super) fn location(profile: &ProfileInfo) -> String {
    if !profile.remote_url.is_empty() {
        format!("{} · {}", profile.name, label("deerflow.team.remote"))
    } else {
        profile.workspace.clone()
    }
}
pub(super) fn switch_blocked(state: &ServeState, threads: &[client::ThreadInfo]) -> bool {
    matches!(state, ServeState::RunningExternal | ServeState::Starting)
        || threads.iter().any(|t| {
            matches!(
                t.status.as_str(),
                "running"
                    | "queued"
                    | "submitting"
                    | "waiting_input"
                    | "waiting_approval"
                    | "needs_reply"
                    | "paused"
                    | "cancelling"
                    | "blocked"
            )
        })
}
pub(super) fn verify_switch(
    cli: &TeamCliClient,
    profile: &ProfileInfo,
    doc: &TeamConfigDoc,
    supervisor: &TeamSupervisor,
    restart: bool,
) -> anyhow::Result<()> {
    let node = doc
        .profiles
        .get(&profile.name)
        .ok_or_else(|| anyhow::anyhow!(label("deerflow.team.member_changed")))?;
    let dir = Path::new(&node.workspace);
    anyhow::ensure!(
        profile.remote_url.is_empty()
            && node.remote_url.is_empty()
            && dir.is_absolute()
            && dir.is_dir(),
        label("deerflow.team.bad_workspace")
    );
    anyhow::ensure!(
        cli.list_profiles()?.contains(profile),
        label("deerflow.team.member_changed")
    );
    let index = cli.thread_index()?;
    supervisor.observe_service(index.running);
    let state = supervisor.snapshot().0;
    anyhow::ensure!(
        !switch_blocked(&state, &index.threads)
            && restart == matches!(state, ServeState::RunningManaged { .. }),
        label("deerflow.team.workspace_busy")
    );
    Ok(())
}

impl Waku {
    pub(super) fn team_pick_workspace(
        &mut self,
        profile: ProfileInfo,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let handle = window.window_handle();
        let team = self.team_workbench.selected_team_id.clone();
        let task = self.team_workbench.selected_task_root.clone();
        let receiver = cx.prompt_for_paths(PathPromptOptions {
            files: false,
            directories: true,
            multiple: false,
            prompt: Some(label("deerflow.team.choose_workspace").into()),
        });
        cx.spawn(async move |this, cx| {
            let Ok(Ok(Some(paths))) = receiver.await else {
                return;
            };
            let Some(path) = paths.into_iter().next() else {
                return;
            };
            let _ = handle.update(cx, |_, window, cx| {
                let _ = this.update(cx, |this, cx| {
                    let tw = &this.team_workbench;
                    if tw.selected_team_id == team && tw.selected_task_root == task {
                        this.team_confirm_workspace(profile, path, window, cx);
                    }
                });
            });
        })
        .detach()
    }

    pub(super) fn team_confirm_workspace(
        &mut self,
        profile: ProfileInfo,
        path: PathBuf,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        let Some(team_id) = tw.selected_team_id.clone() else {
            return;
        };
        if self.workspace_page != WorkspacePage::Team
            || tw.busy()
            || tw.modal_open()
            || !profile.remote_url.is_empty()
            || !tw.profiles.contains(&profile)
            || path == Path::new(&profile.workspace)
        {
            return;
        }
        if tw.running() || switch_blocked(&tw.serve_state, &tw.work.threads) {
            tw.error = Some(label("deerflow.team.workspace_busy").into());
        } else {
            tw.confirm = Some(TeamConfirm::Workspace {
                team_id,
                profile,
                path,
            });
            tw.modal_focus.enter(None, window, cx);
        }
        cx.notify()
    }

    pub(super) fn team_apply_workspace(
        &mut self,
        profile: ProfileInfo,
        path: PathBuf,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        if tw.busy() || tw.running() || switch_blocked(&tw.serve_state, &tw.work.threads) {
            tw.error = Some(label("deerflow.team.workspace_busy").into());
            return;
        }
        let restart = matches!(tw.serve_state, ServeState::RunningManaged { .. });
        let mut doc = tw.config_doc.clone();
        let Some(node) = doc.profiles.get_mut(&profile.name) else {
            tw.error = Some(label("deerflow.team.member_changed").into());
            return;
        };
        let Some(dir) = path
            .to_str()
            .filter(|s| s.trim() == *s && path.is_absolute())
        else {
            tw.error = Some(label("deerflow.team.bad_workspace").into());
            return;
        };
        node.workspace = dir.to_owned();
        self.save_team_document(doc, None, restart, Some(profile), cx)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn never_switch_active_or_external_profiles() {
        assert!(switch_blocked(&ServeState::RunningExternal, &[]));
        assert!(!switch_blocked(&ServeState::RunningManaged { pid: 5 }, &[]));
        let mut m = client::ThreadInfo::default();
        for s in [
            "paused",
            "running",
            "waiting_approval",
            "needs_reply",
            "blocked",
        ] {
            m.status = s.into();
            assert!(switch_blocked(
                &ServeState::Stopped,
                std::slice::from_ref(&m)
            ))
        }
    }
}
