use std::collections::{BTreeMap, VecDeque};
use std::io::{BufRead, BufReader};
use std::path::PathBuf;
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use anyhow::Context as _;

const MAX_LOG_LINES: usize = 100;

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ServeState {
    Stopped,
    Starting,
    RunningManaged { pid: u32 },
    RunningExternal,
    Failed(String),
}

struct SupervisorInner {
    state: ServeState,
    child: Option<Child>,
    started_at: Option<Instant>,
    logs: VecDeque<String>,
}

#[derive(Clone)]
pub struct TeamSupervisor {
    inner: Arc<Mutex<SupervisorInner>>,
}

impl Default for TeamSupervisor {
    fn default() -> Self {
        Self::new()
    }
}

impl TeamSupervisor {
    pub fn new() -> Self {
        Self {
            inner: Arc::new(Mutex::new(SupervisorInner {
                state: ServeState::Stopped,
                child: None,
                started_at: None,
                logs: VecDeque::with_capacity(MAX_LOG_LINES),
            })),
        }
    }

    pub fn observe_service(&self, running: bool) {
        let mut guard = self.inner.lock().unwrap();
        Self::refresh_child_locked(&mut guard);
        if guard.child.is_none() {
            if running {
                guard.state = ServeState::RunningExternal;
            } else if matches!(guard.state, ServeState::RunningExternal) {
                guard.state = ServeState::Stopped;
            }
        }
    }

    pub fn snapshot(&self) -> (ServeState, Vec<String>) {
        let mut guard = self.inner.lock().unwrap();
        Self::refresh_child_locked(&mut guard);
        (guard.state.clone(), guard.logs.iter().cloned().collect())
    }

    pub fn start(
        &self,
        bin: &PathBuf,
        config_path: &PathBuf,
        tokens: &BTreeMap<String, String>,
    ) -> anyhow::Result<()> {
        let mut guard = self.inner.lock().unwrap();
        Self::refresh_child_locked(&mut guard);
        if matches!(
            guard.state,
            ServeState::Starting | ServeState::RunningManaged { .. }
        ) {
            return Ok(());
        }

        let mut command = Command::new(bin);
        command
            .arg("--config")
            .arg(config_path)
            .arg("serve")
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());

        for (env_name, secret) in tokens {
            if !env_name.trim().is_empty() && !secret.is_empty() {
                command.env(env_name.trim(), secret);
            }
        }
        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            command.creation_flags(0x0800_0000);
        }

        let mut child = command
            .spawn()
            .with_context(|| tr!("deerflow.team.start_failed", command = bin.display()))?;
        let pid = child.id();

        if let Some(stdout) = child.stdout.take() {
            let shared = Arc::clone(&self.inner);
            std::thread::spawn(move || pump_stream(stdout, shared));
        }
        if let Some(stderr) = child.stderr.take() {
            let shared = Arc::clone(&self.inner);
            std::thread::spawn(move || pump_stream(stderr, shared));
        }

        guard.child = Some(child);
        guard.started_at = Some(Instant::now());
        guard.state = ServeState::RunningManaged { pid };
        push_log_locked(
            &mut guard.logs,
            format!("[desktop] started agent-team serve (pid {pid})"),
        );
        Ok(())
    }

    pub fn stop(&self) {
        let mut child_opt = {
            let mut guard = self.inner.lock().unwrap();
            guard.state = ServeState::Stopped;
            guard.started_at = None;
            push_log_locked(
                &mut guard.logs,
                "[desktop] stopping agent-team serve".to_owned(),
            );
            guard.child.take()
        };
        if let Some(mut child) = child_opt.take() {
            let _ = child.kill();
            let _ = child.wait();
        }
    }

    pub fn restart(
        &self,
        bin: &PathBuf,
        config_path: &PathBuf,
        tokens: &BTreeMap<String, String>,
    ) -> anyhow::Result<()> {
        self.stop();
        self.start(bin, config_path, tokens)
    }

    fn refresh_child_locked(guard: &mut SupervisorInner) {
        let Some(child) = guard.child.as_mut() else {
            return;
        };
        match child.try_wait() {
            Ok(Some(status)) => {
                let logs_text = guard
                    .logs
                    .iter()
                    .rev()
                    .take(10)
                    .cloned()
                    .collect::<Vec<_>>()
                    .join("\n");
                let lower = logs_text.to_lowercase();
                let is_external_lock = lower.contains("already running")
                    || lower.contains("another agent-team serve")
                    || lower.contains("database is locked")
                    || lower.contains("lock");
                guard.child = None;
                let quick_exit = guard
                    .started_at
                    .is_some_and(|t| t.elapsed() < Duration::from_secs(5));
                guard.started_at = None;
                if is_external_lock && quick_exit {
                    guard.state = ServeState::RunningExternal;
                } else if status.success() {
                    guard.state = ServeState::Stopped;
                } else {
                    let last = guard
                        .logs
                        .back()
                        .cloned()
                        .unwrap_or_else(|| tr!("deerflow.team.exit_error", status = status));
                    guard.state = ServeState::Failed(last);
                }
            }
            Ok(None) => {}
            Err(error) => {
                guard.child = None;
                guard.started_at = None;
                guard.state = ServeState::Failed(error.to_string());
            }
        }
    }
}

impl Drop for TeamSupervisor {
    fn drop(&mut self) {
        if Arc::strong_count(&self.inner) == 1 {
            self.stop();
        }
    }
}

fn push_log_locked(logs: &mut VecDeque<String>, line: String) {
    if logs.len() >= MAX_LOG_LINES {
        logs.pop_front();
    }
    logs.push_back(line);
}

fn pump_stream<R: std::io::Read>(reader: R, shared: Arc<Mutex<SupervisorInner>>) {
    let buf = BufReader::new(reader);
    for line in buf.lines().map_while(Result::ok) {
        let mut guard = shared.lock().unwrap();
        push_log_locked(&mut guard.logs, line);
    }
}
