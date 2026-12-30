use std::cell::{Cell, RefCell};
use std::collections::{HashMap, HashSet, VecDeque};
use std::ops::Range;
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{DateTime, Local, Utc};
use crossbeam_channel::{Receiver, Sender, unbounded};
use gpui::{
    Animation, AnimationExt, AnyElement, App, Bounds, ClipboardEntry, ClipboardItem, Context, Div,
    Entity, ExternalPaths, FocusHandle, Focusable, FontWeight, Hsla, IntoElement, KeyDownEvent,
    ListAlignment, ListOffset, ListState, MouseButton, MouseDownEvent, MouseMoveEvent,
    MouseUpEvent, NavigationDirection, ObjectFit, PathPromptOptions, Pixels, Render, ScrollHandle,
    SharedString, Stateful, StyleRefinement, TextRun, WeakEntity, Window, WindowBounds, canvas,
    div, ease_out_quint, fill, font, img, linear_color_stop, linear_gradient, list, point,
    prelude::*, pulsating_between, px, rgb,
};
use uuid::Uuid;

use crate::checkpoint;
use crate::composer_complete::{FileEntry, SlashCommand};
use crate::computer_use::{
    ComputerPermissions, ComputerTarget, ComputerUsePhase, ComputerUseState,
    PendingComputerApproval,
};
use crate::driver::{self, DriverHandle, DriverStartOptions, SessionOptions};
use crate::git_branch::BranchSnapshot;
use crate::input::{ComposerAttachmentPaste, ComposerEvent, ComposerInput, InputEvent, TextInput};
use crate::md;
use crate::model::{
    ActivityItem, ActivityKind, AgentSession, BackgroundWorkEvent, BackgroundWorkItem,
    BackgroundWorkKey, BackgroundWorkKind, BackgroundWorkStatus, Checkpoint, CheckpointStatus,
    ContextUsage, DriverEvent, FavoriteModel, Message, MessageAttachment, MessageRole,
    PendingPermission, Project, ProviderKind, ProviderModel, ProviderProbe, ProviderResumeCursor,
    ProviderSessionHistory, ProviderSessionSummary, QueuedMessage, ReasoningBlock, RuntimeMode,
    SessionStatus, SessionWorkspace, TranscriptBlock, TurnStatus, UserInputAnswer,
    UserInputQuestion, compact_path, unix_time, unix_time_millis,
};
use unicode_segmentation::UnicodeSegmentation;

use crate::md::render::{
    Ctx as MarkdownCtx, MarkdownView, Metrics as MarkdownMetrics, Palette as MarkdownPalette,
    TranscriptSelection,
};
use crate::ui::menu::{
    ConfirmEntry, ContextMenuHandle, DismissMenu, MenuAlign, MenuItem, SelectNextEntry,
    SelectNextTab, SelectPreviousEntry, SelectPreviousTab, context_menu, dropdown_menu, popover,
};
use crate::ui::scrollbar::{self, ScrollbarState};
use crate::ui::tooltip::Tooltip;

use crate::browser::BrowserView;
use crate::persistence::{
    ComposerDraftStore, ComposerDrafts, DEFAULT_RIGHT_PANEL_WIDTH, DEFAULT_SIDEBAR_WIDTH,
    PersistedState, PersistedWindowState, SidebarGrouping, SidebarOrdering, StateStore,
};
use crate::query::{Query, QueryCache};
use crate::review_diff::{Snapshot as ReviewDiffSnapshot, Source as ReviewDiffSource};
use crate::terminal::TerminalView;
use crate::theme::{Theme, ThemePreference, sp};
use crate::ui::text_field::TextField;
use crate::ui::{
    MenuChip, ProjectNameSelector, activity_icon, activity_noun, contain_scroll, file_icon, icon,
    icon_button, motion, provider_color, provider_mark, status_color, toggle_switch,
};
use crate::{
    CancelTaskSwitch, CancelTurn, CloseFind, CloseWindow, ConfirmTaskSwitch, CopySelection,
    FindNext, FindPrevious, FocusComposer, NavigateBack, NavigateForward, NewProject, NewSession,
    OpenFind, OpenFindReplace, OpenResumePicker, OpenSettings, ReplaceAllMatches, SaveFile,
    SelectFirstTask, SelectLastTask, SwitchTaskBackward, SwitchTaskForward, ToggleCommandPalette,
    ToggleFindCaseSensitive, ToggleFindRegex, ToggleFindWholeWord, ToggleFpsCounter,
    ToggleModelPicker, ToggleRightPanel, ToggleSidebar, ToggleUsagePanel,
};

#[cfg(target_os = "macos")]
const TRAFFIC_LIGHT_CLEARANCE: f32 = 86.0;
#[cfg(not(target_os = "macos"))]
const TRAFFIC_LIGHT_CLEARANCE: f32 = 8.0;
const CONTENT_MAX_WIDTH: f32 = 720.0;
/// Menu-registry id of the composer's model picker, shared by its render site
/// and the primary-modifier `/` toggle action.
const MODEL_PICKER_MENU_ID: &str = "provider-model-picker";
const BRANCH_PICKER_MENU_ID: &str = "workspace-branch-picker";
const BRANCH_PICKER_ROW_HEIGHT: f32 = 26.0;
const SIDEBAR_MIN_WIDTH: f32 = 180.0;
const SIDEBAR_MAX_WIDTH: f32 = 420.0;
const UPDATER_BUTTON_COLLAPSED_WIDTH: f32 = 20.0;
const UPDATER_BUTTON_EXPANDED_WIDTH: f32 = 58.0;
const RIGHT_PANEL_MIN_WIDTH: f32 = 280.0;
const RIGHT_PANEL_MAX_WIDTH: f32 = 1000.0;
const DEFAULT_FILE_TREE_WIDTH: f32 = 184.0;
const FILE_TREE_MIN_WIDTH: f32 = 140.0;
const FILE_TREE_MAX_WIDTH: f32 = 360.0;
const FILE_EDITOR_MIN_WIDTH: f32 = 140.0;
const FILE_EDITOR_INITIAL_WIDTH: f32 = 500.0;
const REVIEW_INITIAL_WIDTH: f32 = 820.0;
const MAIN_PANEL_MIN_WIDTH: f32 = 360.0;
const FOLLOWUP_TURN_TOP_GAP: f32 = 48.0;
const NAVIGATION_RAIL_WIDTH: f32 = 44.0;
const NAVIGATION_RAIL_LEFT: f32 = 16.0;
const NAVIGATION_RAIL_CONTENT_GAP: f32 = 16.0;
const NAVIGATION_RAIL_VIEWPORT_HEIGHT_RATIO: f32 = 0.80;
const NAVIGATION_RAIL_TICK_WIDTH: f32 = 32.0;
const NAVIGATION_RAIL_TICK_HEIGHT: f32 = 2.0;
const NAVIGATION_RAIL_TICK_GAP: f32 = 10.0;
const NAVIGATION_RAIL_INACTIVE_OPACITY: f32 = 0.45;
const NAVIGATION_RAIL_TURN_HEIGHT: f32 = NAVIGATION_RAIL_TICK_HEIGHT + NAVIGATION_RAIL_TICK_GAP;
const NAVIGATION_RAIL_FADE_HEIGHT: f32 = 20.0;
const NAVIGATION_RAIL_ANIMATION_DURATION: Duration = Duration::from_millis(300);
const ESCAPE_STOP_CONFIRMATION_TIMEOUT: Duration = Duration::from_secs(3);
/// Presentation pacing only. The app sleeps until a provider or background
/// result wakes it, then uses this cadence while streamed chunks remain.
/// Chunks queue for a full interval and fold into one drain → one notify →
/// one remeasure, so the per-commit parse/flatten/highlight work runs at ~8 Hz
/// regardless of the provider's chunk rate, and the veil dissolve spans the
/// gap so streamed text still reads as continuous.
const STREAM_FRAME_INTERVAL: Duration = Duration::from_millis(120);
/// How long a session may sit untouched before its provider process is released.
/// Codex and Pi stay resident between turns, so without this an afternoon of
/// abandoned tasks is an afternoon of idle agent processes.
const IDLE_SESSION_TIMEOUT: Duration = Duration::from_secs(30 * 60);
const IDLE_SESSION_SWEEP_INTERVAL: Duration = Duration::from_secs(5 * 60);
const BACKGROUND_WORK_REFRESH_INTERVAL: Duration = Duration::from_secs(5);
const BACKGROUND_WORK_TICK_INTERVAL: Duration = Duration::from_secs(1);
// Safety-net fallback poll; live schedule completions arrive via DFACP/1 WATCH
// and runtime status_changed push events.
const SCHEDULE_NOTIFICATION_POLL_INTERVAL: Duration = Duration::from_secs(30);
const STREAM_SAVE_INTERVAL: Duration = Duration::from_secs(1);
/// Zed keeps status toasts on screen for ten seconds, pausing the countdown
/// while the pointer is over the toast so a long message remains readable.
const DEFAULT_TOAST_DURATION: Duration = Duration::from_secs(5);
const MINIMUM_TOAST_RESUME_DURATION: Duration = Duration::from_millis(800);
const TOAST_ANIMATION_DURATION: Duration = Duration::from_millis(150);
const TASK_NOTIFICATION_TAG_PREFIX: &str = "waku-task:";
const SCHEDULE_SESSION_NOTIFICATION_TAG_PREFIX: &str = "waku-schedule-session:";
const SCHEDULE_PAGE_NOTIFICATION_TAG_PREFIX: &str = "waku-schedule-page:";

#[derive(Clone, Debug, Eq, PartialEq)]
pub(crate) enum NotificationTarget {
    Task(Uuid),
    ScheduleSession(Uuid),
    SchedulePage,
}

pub(crate) fn task_notification_tag(session_id: Uuid) -> String {
    format!("{TASK_NOTIFICATION_TAG_PREFIX}{session_id}")
}

pub(crate) fn task_id_from_notification_tag(tag: &str) -> Option<Uuid> {
    tag.strip_prefix(TASK_NOTIFICATION_TAG_PREFIX)?.parse().ok()
}

pub(crate) fn schedule_session_notification_tag(session_id: Uuid, occurrence_id: &str) -> String {
    format!("{SCHEDULE_SESSION_NOTIFICATION_TAG_PREFIX}{session_id}:{occurrence_id}")
}

pub(crate) fn schedule_page_notification_tag(occurrence_id: &str) -> String {
    format!("{SCHEDULE_PAGE_NOTIFICATION_TAG_PREFIX}{occurrence_id}")
}

pub(crate) fn notification_target_from_tag(tag: &str) -> Option<NotificationTarget> {
    if let Some(session_id) = task_id_from_notification_tag(tag) {
        return Some(NotificationTarget::Task(session_id));
    }
    if let Some(rest) = tag.strip_prefix(SCHEDULE_SESSION_NOTIFICATION_TAG_PREFIX) {
        let (session_str, occurrence_id) = rest.split_once(':')?;
        if occurrence_id.is_empty() {
            return None;
        }
        return Some(NotificationTarget::ScheduleSession(
            session_str.parse().ok()?,
        ));
    }
    if let Some(occurrence_id) = tag.strip_prefix(SCHEDULE_PAGE_NOTIFICATION_TAG_PREFIX)
        && !occurrence_id.is_empty()
    {
        return Some(NotificationTarget::SchedulePage);
    }
    None
}

fn signal_event_pump(wake: &smol::channel::Sender<()>) {
    let _ = wake.try_send(());
}

/// Source bytes of parsed messages kept across session switches.
///
/// Measured at ~17x expansion into parsed structures, plus flattened text and
/// shaped runs on top, so this is bounded by source size rather than entry
/// count — one long message costs far more than several short ones. 512 KB
/// holds several sessions' transcripts for a few MB of structures.
const MAX_CACHED_MESSAGE_SOURCE_BYTES: usize = 512 * 1024;
/// Projects whose workspace lookups are remembered — branch, diff listing,
/// working tree. A window rarely has more than a handful open, and the diff
/// and tree caches are invalidated on every refresh, so they hold one entry in
/// practice. 8 is generous and caps the tree cache, the only large one, at a
/// few hundred KB.
const MAX_CACHED_WORKSPACES: usize = 8;
const STREAM_REMEASURE_TAIL_ROWS: usize = 3;
/// Top-level markdown blocks the live reasoning peek renders, counted from
/// the tail. The peek is a 400 px viewport pinned to the newest thought, so
/// this only bounds how far a mid-stream scrollback reaches — the full trace
/// renders once the turn settles. 48 blocks is far more than the viewport
/// shows and keeps a long think from costing O(document) per pulse tick.
const LIVE_REASONING_TAIL_BLOCKS: usize = 48;
/// Source bytes the live reasoning peek keeps parsed, counted from the tail.
/// Markdown cost is O(rendered source) per pulse tick regardless of block
/// shape — a wall-of-text think is one giant paragraph and a bulleted think
/// one giant list, so the block cap above bounds neither. Six KB is several
/// viewports of scrollback; the full trace renders once the turn settles.
const LIVE_REASONING_WINDOW_TARGET: usize = 6 * 1024;
/// Slide hysteresis: the window re-anchors (and the peek reparses from a
/// fresh view) only once the tail outgrows this. Fast reasoning can append
/// several KB per commit, so the gap to the target is deliberately wide —
/// a slide costs a full window rebuild, and sliding every commit would pay
/// it at commit rate.
const LIVE_REASONING_WINDOW_MAX: usize = 18 * 1024;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum StreamPhase {
    Text,
    Reasoning,
    Activity,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum StreamDeltaKind {
    Text,
    Reasoning,
    Acp,
}

#[derive(Clone, Debug, Eq, PartialEq)]
enum ModelPickerTab {
    Favorites,
    Provider(ProviderKind),
    Supplier(String),
}

impl ModelPickerTab {
    fn provider(&self) -> Option<ProviderKind> {
        match self {
            Self::Favorites => None,
            Self::Provider(kind) => Some(*kind),
            Self::Supplier(_) => Some(ProviderKind::DeerFlow),
        }
    }

    fn contains_model(&self, provider: ProviderKind, model: &ProviderModel) -> bool {
        match self {
            Self::Favorites => false,
            Self::Provider(kind) => *kind == provider && model.supplier.is_none(),
            Self::Supplier(id) => {
                provider == ProviderKind::DeerFlow
                    && model
                        .supplier
                        .as_ref()
                        .is_some_and(|supplier| supplier.id == *id)
            }
        }
    }
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
enum BranchPickerMode {
    #[default]
    Browse,
    Create,
}

#[derive(Clone, Debug, Eq, PartialEq)]
enum BranchPickerAction {
    Checkout(String),
    Create,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum WorkspacePage {
    Chat,
    Team,
    Schedules,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum SettingsPage {
    Channels,
    Team,
    DeerFlow,
    DeerFlowModels,
    DeerFlowTools,
    DeerFlowMemory,
    DeerFlowAdvanced,
    DeerFlowSkillCenter,
    General,
    Providers,
    Skills,
    Daemon,
    ComputerUse,
    Appearance,
}

impl SettingsPage {
    /// Computer Use is still experimental, so only development builds expose
    /// its navigation entry points. Keeping this decision on the page itself
    /// makes the Settings sidebar and command palette use the same gate.
    fn is_visible_in_navigation(self) -> bool {
        matches!(
            self,
            Self::DeerFlow
                | Self::Channels
                | Self::Team
                | Self::DeerFlowModels
                | Self::DeerFlowTools
                | Self::DeerFlowMemory
                | Self::DeerFlowAdvanced
                | Self::DeerFlowSkillCenter
                | Self::Appearance
                | Self::Daemon
        )
    }

    fn is_deerflow(self) -> bool {
        matches!(
            self,
            Self::DeerFlow
                | Self::DeerFlowModels
                | Self::DeerFlowTools
                | Self::DeerFlowAdvanced
                | Self::DeerFlowSkillCenter
        )
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum PanelResizeTarget {
    Sidebar,
    RightPanel,
    FileTree,
}

#[derive(Clone, Copy, Debug)]
struct PanelResizeDrag {
    target: PanelResizeTarget,
    start_mouse_x: f32,
    start_width: f32,
}

#[derive(Debug)]
struct ToastState {
    message: String,
    tone: ToastTone,
    id: u64,
    timer_generation: u64,
    duration_remaining: Duration,
    timer_started: Option<Instant>,
    hovered: bool,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum ToastTone {
    Alert,
    Success,
}

fn paused_toast_duration(remaining: Duration, elapsed: Duration) -> Duration {
    remaining
        .saturating_sub(elapsed)
        .max(MINIMUM_TOAST_RESUME_DURATION)
}

/// A file dropped onto the composer, staged as a chip until the next
/// submission carries it as an `@` mention.
#[derive(Clone, Debug)]
struct ComposerAttachment {
    /// Materialized path on the daemon host. This is the only path sent to a
    /// provider or persisted with a task.
    path: PathBuf,
    /// Ephemeral decoded client image used only for an immediate preview after
    /// upload. It is never persisted or sent to the daemon.
    client_preview_image: Option<Arc<gpui::Image>>,
    /// What the submission sends: relative to the project root when the file
    /// is inside it, absolute otherwise, directories with a trailing slash.
    mention: String,
    /// Basename drawn on the chip.
    name: SharedString,
    is_dir: bool,
    /// Whether the chip shows a thumbnail. Decided by extension at drop time
    /// so render never touches the filesystem.
    is_image: bool,
    /// Daemon-issued durable reference retained by task persistence.
    blob_reference: Option<String>,
}

#[derive(Clone, Debug)]
enum RemoteImageState {
    Loading,
    Ready(Arc<gpui::Image>),
    Unavailable,
}

/// One accepted composer submission. `prompt` preserves the composer and
/// transcript syntax; provider-specific command syntax resolves only at the
/// transport boundary. Presentation metadata keeps appended attachment
/// mentions out of the user bubble.
#[derive(Clone, Debug)]
struct ComposerSubmission {
    prompt: String,
    display_content: Option<String>,
    attachments: Vec<MessageAttachment>,
}

impl ComposerSubmission {
    fn plain(prompt: String) -> Self {
        Self {
            prompt,
            display_content: None,
            attachments: Vec::new(),
        }
    }

    fn into_queued_message(self) -> QueuedMessage {
        QueuedMessage::with_presentation(self.prompt, self.display_content, self.attachments)
    }

    fn from_queued_message(message: QueuedMessage) -> Self {
        Self {
            prompt: message.content,
            display_content: message.display_content,
            attachments: message.attachments,
        }
    }

    /// Human-facing task text for titles and generated worktree names. An
    /// attachment-only submission uses basenames instead of its transport
    /// paths; providers still receive `prompt` unchanged.
    fn human_prompt(&self) -> String {
        waku_protocol::model::human_prompt(
            &self.prompt,
            self.display_content.as_deref(),
            &self.attachments,
        )
    }
}

/// Whether an untouched session's provider process may be released.
///
/// A session mid-turn is not idle however long it has been quiet: a slow tool
/// call, or an approval waiting on the user, must not have its agent pulled out
/// from under it.
fn session_is_reapable(
    session: Option<&AgentSession>,
    idle_for: Duration,
    has_live_background_work: bool,
) -> bool {
    !has_live_background_work
        && idle_for >= IDLE_SESSION_TIMEOUT
        && session.is_none_or(|session| {
            session.active_turn_id().is_none()
                && matches!(session.status, SessionStatus::Idle | SessionStatus::Failed)
        })
}

fn sanitize_panel_width(width: f32, default: f32, min: f32, max: f32) -> f32 {
    if width.is_finite() {
        width.clamp(min, max)
    } else {
        default
    }
}

fn persisted_window_state(
    bounds: Bounds<Pixels>,
    maximized: bool,
    display: Option<Uuid>,
) -> PersistedWindowState {
    PersistedWindowState {
        x: f32::from(bounds.origin.x),
        y: f32::from(bounds.origin.y),
        width: f32::from(bounds.size.width),
        height: f32::from(bounds.size.height),
        maximized,
        display,
    }
}

fn fitted_file_tree_width(panel_width: f32, file_tree_width: f32) -> f32 {
    let maximum = FILE_TREE_MAX_WIDTH
        .min(panel_width - FILE_EDITOR_MIN_WIDTH)
        .max(FILE_TREE_MIN_WIDTH);
    sanitize_panel_width(
        file_tree_width,
        DEFAULT_FILE_TREE_WIDTH.clamp(FILE_TREE_MIN_WIDTH, maximum),
        FILE_TREE_MIN_WIDTH,
        maximum,
    )
}

fn widened_panel_width_for_file_editor(panel_width: f32, file_tree_width: f32) -> f32 {
    let panel_width = sanitize_panel_width(
        panel_width,
        DEFAULT_RIGHT_PANEL_WIDTH,
        RIGHT_PANEL_MIN_WIDTH,
        RIGHT_PANEL_MAX_WIDTH,
    );
    let file_tree_width = sanitize_panel_width(
        file_tree_width,
        DEFAULT_FILE_TREE_WIDTH,
        FILE_TREE_MIN_WIDTH,
        FILE_TREE_MAX_WIDTH,
    );
    panel_width
        .max(file_tree_width + FILE_EDITOR_INITIAL_WIDTH)
        .min(RIGHT_PANEL_MAX_WIDTH)
}

fn widened_panel_width_for_review(panel_width: f32) -> f32 {
    sanitize_panel_width(
        panel_width,
        DEFAULT_RIGHT_PANEL_WIDTH,
        RIGHT_PANEL_MIN_WIDTH,
        RIGHT_PANEL_MAX_WIDTH,
    )
    .max(REVIEW_INITIAL_WIDTH)
}

fn fitted_panel_widths(
    viewport_width: f32,
    sidebar_visible: bool,
    right_panel_visible: bool,
    sidebar_width: f32,
    right_panel_width: f32,
) -> (f32, f32) {
    let sidebar_min = if sidebar_visible {
        SIDEBAR_MIN_WIDTH
    } else {
        0.0
    };
    let right_panel_min = if right_panel_visible {
        RIGHT_PANEL_MIN_WIDTH
    } else {
        0.0
    };
    let mut sidebar = if sidebar_visible {
        sanitize_panel_width(
            sidebar_width,
            DEFAULT_SIDEBAR_WIDTH,
            SIDEBAR_MIN_WIDTH,
            SIDEBAR_MAX_WIDTH,
        )
    } else {
        0.0
    };
    let mut right_panel = if right_panel_visible {
        sanitize_panel_width(
            right_panel_width,
            DEFAULT_RIGHT_PANEL_WIDTH,
            RIGHT_PANEL_MIN_WIDTH,
            RIGHT_PANEL_MAX_WIDTH,
        )
    } else {
        0.0
    };

    let available = (viewport_width - MAIN_PANEL_MIN_WIDTH).max(0.0);
    let mut overflow = (sidebar + right_panel - available).max(0.0);
    let right_reduction = overflow.min((right_panel - right_panel_min).max(0.0));
    right_panel -= right_reduction;
    overflow -= right_reduction;
    let sidebar_reduction = overflow.min((sidebar - sidebar_min).max(0.0));
    sidebar -= sidebar_reduction;
    overflow -= sidebar_reduction;

    // The configured minimum window easily fits both panel minima. This final
    // fallback only protects layout if the host temporarily reports a smaller
    // viewport during a resize or display transition.
    if overflow > 0.0 {
        let right_reduction = overflow.min(right_panel);
        right_panel -= right_reduction;
        overflow -= right_reduction;
        sidebar = (sidebar - overflow).max(0.0);
    }

    (sidebar, right_panel)
}

#[derive(Clone, Debug, Eq, PartialEq)]
enum RightPanelSurface {
    BotToday,
    DeerFlowTasks,
    Browser(Uuid),
    Terminal(Uuid),
    BackgroundWork {
        key: BackgroundWorkKey,
        title: String,
    },
    Files,
    Published(right_panel::Published),
    Diff,
    File(String),
}

/// A turn whose checkpoint still has to be captured.
struct PendingCheckpointCapture {
    session_id: Uuid,
    turn_count: usize,
    project_path: PathBuf,
}

/// Sessions between accepting a submission and handing it to a provider.
///
/// Worktree creation and the pre-turn checkpoint both run off the UI thread,
/// but neither operation has a safe interrupt contract. Keeping this separate
/// from [`SessionStatus`] lets the composer distinguish that non-cancellable
/// preparation window from a connecting provider that can already be stopped.
struct PreparedSubmission {
    created_topic: Option<serde_json::Value>,
    workspace: SessionWorkspace,
    checkpoint_warning: Option<anyhow::Error>,
    /// `None` reuses an already-live runtime. `Some` contains the result of a
    /// provider process start performed on the background executor.
    driver: Option<anyhow::Result<PreparedDriver>>,
}

/// Everything needed to start a provider process, captured while the session
/// is still on the UI thread. `cwd` is replaced with the materialized
/// worktree path by the background preparation task.
struct DriverStartRequest {
    new_topic: Option<serde_json::Value>,
    session_id: Uuid,
    provider: ProviderKind,
    options: DriverStartOptions,
    event_wake: smol::channel::Sender<()>,
    daemon: waku_client::DaemonSupervisor,
}

/// A provider process that has started off-thread but is not installed into
/// Waku's runtime map yet. Its event receiver safely buffers early events.
struct PreparedDriver {
    handle: DriverHandle,
    events: Receiver<DriverEvent>,
}

struct RemoteTaskStateSnapshot {
    connection: Uuid,
    projects: Vec<Project>,
    sessions: Vec<AgentSession>,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
struct EscapeStopTarget {
    session_id: Uuid,
    turn_id: Option<Uuid>,
}

impl EscapeStopTarget {
    fn for_session(session: &AgentSession) -> Self {
        Self {
            session_id: session.id,
            turn_id: session.active_turn_id(),
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum EscapeStopPress {
    Arm(EscapeStopArm),
    Stop,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
struct EscapeStopArm {
    target: EscapeStopTarget,
    expires_at: Instant,
}

#[derive(Default)]
struct EscapeStopConfirmation {
    arm: Option<EscapeStopArm>,
}

impl EscapeStopConfirmation {
    fn press(&mut self, target: EscapeStopTarget, now: Instant) -> EscapeStopPress {
        if self
            .arm
            .is_some_and(|arm| arm.target == target && now < arm.expires_at)
        {
            self.arm = None;
            EscapeStopPress::Stop
        } else {
            let arm = EscapeStopArm {
                target,
                expires_at: now + ESCAPE_STOP_CONFIRMATION_TIMEOUT,
            };
            self.arm = Some(arm);
            EscapeStopPress::Arm(arm)
        }
    }

    fn is_armed_for(&self, target: EscapeStopTarget, now: Instant) -> bool {
        self.arm
            .is_some_and(|arm| arm.target == target && now < arm.expires_at)
    }

    fn expire(&mut self, arm: EscapeStopArm) -> bool {
        if self.arm != Some(arm) {
            return false;
        }
        self.arm = None;
        true
    }

    fn clear(&mut self) {
        self.arm = None;
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum EventPumpSchedule {
    Idle,
    StreamFrame,
    BackgroundOutput(Duration),
}

/// One cached island of the root view: a region rendered by delegating back
/// into [`Waku`] under its own view identity.
///
/// All state stays on the root entity; what the island buys is scope for
/// gpui's cached-view machinery. The pulse clock and the streaming veil lease
/// `window.current_view()`, so their ~30 fps ticks dirty only the island
/// hosting the animation while every sibling island replays its cached
/// subtree instead of rebuilding. Observing the root preserves the old
/// invalidation semantics exactly — any root notify still re-renders every
/// island — so caching cannot show state the single-view architecture would
/// have repainted.
struct WakuPane {
    waku: Option<WeakEntity<Waku>>,
    content: fn(&mut Waku, &mut Window, &mut Context<Waku>) -> AnyElement,
}

impl WakuPane {
    fn new(
        content: fn(&mut Waku, &mut Window, &mut Context<Waku>) -> AnyElement,
        cx: &mut App,
    ) -> Entity<Self> {
        cx.new(|_| Self {
            waku: None,
            content,
        })
    }

    fn bind(&mut self, waku: &Entity<Waku>, cx: &mut Context<Self>) {
        self.waku = Some(waku.downgrade());
        cx.observe(waku, |_, waku, cx| {
            // A panel slide notifies the root at display rate for its 200ms,
            // and this fan-out would price every one of those ticks at a
            // three-island rebuild. Skipping it hands the decision to the
            // cached-view keys: the sliding panel (its clip moves) and the
            // transcript (its bounds move) miss their caches and re-render
            // with fresh state anyway, while the island nothing is moving
            // re-plays its cached subtree. Root-state changes it displays
            // can wait out the slide: updates born inside an island
            // (terminal output, pulse leases) dirty their ancestor pane
            // without this observer, and the slide's retirement notify
            // below re-runs the fan-out, so nothing outlasts the 200ms.
            if !waku.read(cx).panels_sliding() {
                cx.notify();
            }
        })
        .detach();
    }
}

impl Render for WakuPane {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let Some(waku) = self.waku.as_ref().and_then(WeakEntity::upgrade) else {
            return gpui::div().into_any_element();
        };
        let content = self.content;
        waku.update(cx, |waku, cx| content(waku, window, cx))
    }
}

struct CachedFileMarkdown {
    path: String,
    revision: u64,
    view: MarkdownView,
}

enum RightPanelFileMode {
    Loading,
    Editable,
    LargeText {
        snapshot: Arc<right_panel::LargeFileSnapshot>,
        list_state: ListState,
        scrollbar: Rc<ScrollbarState>,
    },
    Binary {
        total_bytes: u64,
    },
    Error(String),
}

struct RightPanelFileEditor {
    state: Entity<TextInput>,
    disk_content: String,
    writable: bool,
    dirty: bool,
    mode: RightPanelFileMode,
    /// Bumped whenever the displayed content changes (load or edit), so
    /// Markdown preview avoids per-frame full-string equality checks.
    content_revision: u64,
    /// Last `(total_bytes, modified_unix_ms)` observed from the daemon.
    last_disk_stamp: Option<(u64, Option<u64>)>,
    /// A read is in flight on the background executor. Set from the moment the
    /// editor is created, because `render` may not touch the filesystem: until
    /// the first read lands the editor is empty and locked, and that means
    /// "not read yet", never "empty file".
    reading: bool,
    /// Bumped whenever the editor's idea of the file changes, so a read that
    /// started earlier cannot apply over a newer truth — a save in particular,
    /// which makes any read already in flight describe the pre-save file.
    read_epoch: u64,
}

struct RightPanelSessionState {
    visible: bool,
    surfaces: Vec<RightPanelSurface>,
    active_surface: Option<usize>,
    tabs_scroll_handle: ScrollHandle,
    pending_tab_reveal: Option<usize>,
    expanded_paths: HashSet<PathBuf>,
    files_selected_path: Option<String>,
    file_tree_width: f32,
    file_editors: HashMap<String, RightPanelFileEditor>,
    diff_source: ReviewDiffSource,
    diff_snapshot: Option<Arc<ReviewDiffSnapshot>>,
    diff_selected_file: Option<usize>,
    diff_expanded_paths: HashSet<String>,
}

impl RightPanelSessionState {
    fn empty(visible: bool) -> Self {
        Self {
            visible,
            surfaces: Vec::new(),
            active_surface: None,
            tabs_scroll_handle: ScrollHandle::new(),
            pending_tab_reveal: None,
            expanded_paths: HashSet::new(),
            files_selected_path: None,
            file_tree_width: DEFAULT_FILE_TREE_WIDTH,
            file_editors: HashMap::new(),
            diff_source: ReviewDiffSource::default(),
            diff_snapshot: None,
            diff_selected_file: None,
            diff_expanded_paths: HashSet::new(),
        }
    }

    fn take_or_closed(states: &mut HashMap<Uuid, Self>, session_id: Uuid) -> Self {
        states
            .remove(&session_id)
            .unwrap_or_else(|| Self::empty(false))
    }
}

/// One choice in the model-traits menu: a label plus a badge marking the
/// provider's own default, so the current selection and the default read apart.
fn traits_choice(theme: Theme, label: String, is_default: bool, selected: bool) -> MenuItem {
    MenuItem::custom(move |_, _| {
        div()
            .w(px(190.0))
            .py(px(2.0))
            .flex()
            .items_center()
            .gap(px(10.0))
            .child(
                div()
                    .min_w_0()
                    .flex_1()
                    .truncate()
                    .text_color(theme.text_secondary)
                    .child(label.clone()),
            )
            .when(is_default, |element| {
                element.child(
                    div()
                        .h(px(18.0))
                        .px(px(5.0))
                        .flex_none()
                        .rounded(px(4.0))
                        .border_1()
                        .border_color(theme.border_strong)
                        .bg(theme.overlay)
                        .flex()
                        .items_center()
                        .text_size(sp(12.5))
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme.text_tertiary)
                        .child(tr!("common.default")),
                )
            })
            .when(selected, |element| {
                element.child(icon("icons/check.svg", 11.0, theme.text_tertiary))
            })
            .into_any_element()
    })
}

#[derive(Clone, Copy, Debug)]
struct UserMessageAction {
    session_id: Uuid,
    enabled: bool,
    /// The prompt that opened the turn. A turn can hold several user messages
    /// once a steer lands in it, and only the opening one is a rewind
    /// boundary, so this is what the editor and the rewind both address.
    message_id: Uuid,
    turn_count: usize,
}

#[derive(Clone, Copy, Debug)]
struct AssistantMessageAction {
    session_id: Uuid,
    turn_count: usize,
    enabled: bool,
    preparing: bool,
}

#[derive(Clone)]
struct MessageEdit {
    session_id: Uuid,
    /// Identifies the edited bubble outright. Matching by turn alone would
    /// open this one input on every user message the turn holds.
    message_id: Uuid,
    turn_count: usize,
    input: Entity<ComposerInput>,
    attachments: Vec<MessageAttachment>,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
struct TranscriptAnchor {
    session_id: Uuid,
    turn_id: Uuid,
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
struct NavigationRailVisualState {
    emphasized_turn: Option<Uuid>,
}

struct SessionRuntime {
    driver: DriverHandle,
    /// Invalidates stale ApplyOptions responses when settings change again or
    /// this runtime is replaced while the RPC is in flight.
    options_generation: u64,
    deerflow_options_pending: bool,
    cancel_drain: cancel_drain::CancelDrain,
    events: Receiver<DriverEvent>,
    pending_events: VecDeque<DriverEvent>,
    /// Presentation metadata for steering messages awaiting the provider's
    /// accepted/rejected acknowledgement, in transport order.
    pending_steers: VecDeque<ComposerSubmission>,
    /// Local prompts have a replayable acknowledgement with both identities.
    pending_local_prompt: Option<(Uuid, Uuid, u64)>,
    pending_local_permission: Option<SentPermission>,
    local_cancel_generation: Option<u64>,
    model_retry: Option<waku_protocol::model::ModelRetry>,
    steering_run_id: Option<String>,
    stream_phase: Option<StreamPhase>,
    /// The parked-turn notification has fired for the turn in flight, so a
    /// wake that parks again does not repeat it. Cleared when the turn ends.
    park_announced: bool,
    stream_remeasure_pending: bool,
    pending_permission: Option<PendingPermission>,
    permission_queue: VecDeque<PendingPermission>,
    pending_user_input: Option<PendingUserInput>,
    pending_computer_approval: Option<PendingComputerApproval>,
    /// Back-to-front stack of window previews captured during the active turn.
    computer_use_previews: Vec<ComputerUsePreview>,
    computer_session_grants: HashSet<String>,
    last_driver_error: Option<String>,
    failure_notice: Option<TurnFailureNotice>,
    /// When this session last sent or received anything, for idle reaping.
    last_active_at: Instant,
    /// Background-process snapshots are provider IPC. Keep the polling clock
    /// on the runtime so switching tasks never creates duplicate probes.
    last_background_refresh_at: Instant,
}

impl SessionRuntime {
    fn prompt_delivery_uncertain(&self) -> bool {
        self.pending_local_prompt.is_some_and(|(_, _, sent)| sent != self.driver.local_connection_generation())
    }

    fn pending_action_notice(&self) -> Option<&'static str> {
        if let Some(sent) = self.local_cancel_generation {
            return Some(if sent == self.driver.local_connection_generation() {
                crate::i18n::label("deerflow.delivery.stop_requested")
            } else {
                crate::i18n::label("deerflow.delivery.stop_unknown")
            });
        }
        if let Some(sent) = self.pending_local_permission.as_ref() {
            return Some(if sent.generation == self.driver.local_connection_generation() {
                crate::i18n::label("deerflow.delivery.approval_sending")
            } else {
                crate::i18n::label("deerflow.delivery.approval_unknown")
            });
        }
        match self.pending_user_input.as_ref()?.delivery {
            AnswerDelivery::Sending => Some(crate::i18n::label("deerflow.delivery.answer_sending")),
            AnswerDelivery::Unknown => Some(crate::i18n::label("deerflow.delivery.answer_unknown")),
            AnswerDelivery::Editing => None,
        }
    }
}

struct SentPermission {
    request_id: String,
    option_id: String,
    generation: u64,
}

impl SentPermission {
    fn blocks(&self, request_id: &str, option_id: &str, generation: u64) -> bool {
        self.request_id == request_id && (self.generation == generation || self.option_id != option_id)
    }
}

#[derive(Clone)]
struct PendingUserInput {
    request_id: String,
    questions: Vec<UserInputQuestion>,
    question_index: usize,
    selections: HashMap<String, Vec<String>>,
    custom_answers: HashMap<String, String>,
    delivery: AnswerDelivery,
}

#[derive(Clone, Copy, Eq, PartialEq)]
enum AnswerDelivery {
    Editing,
    Sending,
    Unknown,
}

impl PendingUserInput {
    fn new(request_id: String, questions: Vec<UserInputQuestion>) -> Self {
        Self {
            request_id,
            questions,
            question_index: 0,
            selections: HashMap::new(),
            custom_answers: HashMap::new(),
            delivery: AnswerDelivery::Editing,
        }
    }

    fn current_question(&self) -> Option<&UserInputQuestion> {
        self.questions.get(self.question_index)
    }

    fn answers(&self) -> Vec<UserInputAnswer> {
        self.questions
            .iter()
            .map(|question| {
                let custom = self
                    .custom_answers
                    .get(&question.id)
                    .map(|answer| answer.trim())
                    .filter(|answer| !answer.is_empty());
                UserInputAnswer {
                    question_id: question.id.clone(),
                    answers: custom.map_or_else(
                        || {
                            self.selections
                                .get(&question.id)
                                .cloned()
                                .unwrap_or_default()
                        },
                        |answer| vec![answer.to_owned()],
                    ),
                }
            })
            .collect()
    }
}

struct ComputerUsePreview {
    target: Option<ComputerTarget>,
    phase: ComputerUsePhase,
    visible: bool,
    frames: crate::computer_use::PreviewFrames<crate::computer_use::PreviewImage>,
    decode_task: Option<gpui::Task<()>>,
}

#[derive(Debug, Default)]
struct SessionNavigation {
    back: Vec<Uuid>,
    forward: Vec<Uuid>,
    /// The most recently selected unstarted task. The global New Task entry
    /// may reuse it only when it belongs to the currently selected project.
    new_task: Option<Uuid>,
}

impl SessionNavigation {
    fn visit(&mut self, current: Option<Uuid>, next: Uuid) {
        if let Some(current) = current.filter(|current| *current != next) {
            self.back.push(current);
            self.forward.clear();
        }
    }

    fn go_back(&mut self, current: Uuid) -> Option<Uuid> {
        let target = self.back.pop()?;
        self.forward.push(current);
        Some(target)
    }

    fn back_target(&self) -> Option<Uuid> {
        self.back.last().copied()
    }

    fn go_forward(&mut self, current: Uuid) -> Option<Uuid> {
        let target = self.forward.pop()?;
        self.back.push(current);
        Some(target)
    }

    fn forward_target(&self) -> Option<Uuid> {
        self.forward.last().copied()
    }

    fn remove(&mut self, session_id: Uuid) {
        self.back.retain(|entry| *entry != session_id);
        self.forward.retain(|entry| *entry != session_id);
        if self.new_task == Some(session_id) {
            self.new_task = None;
        }
    }

    fn remember_new_task(&mut self, session_id: Uuid) {
        self.new_task = Some(session_id);
    }

    fn remembered_new_task(
        &self,
        sessions: &[AgentSession],
        current_project_id: Uuid,
    ) -> Option<Uuid> {
        self.new_task.filter(|session_id| {
            sessions.iter().any(|session| {
                session.id == *session_id
                    && session.project_id == current_project_id
                    && !session.has_started()
            })
        })
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum SessionActivationTransition {
    Visit,
    Back { from: Uuid },
    Forward { from: Uuid },
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
struct PendingSessionActivation {
    session_id: Uuid,
    transition: SessionActivationTransition,
}

#[derive(Clone)]
struct ActivityScrollViewport {
    scroll_handle: ScrollHandle,
    scrollbar: Rc<ScrollbarState>,
    follow_tail: Rc<Cell<bool>>,
    last_scrolled: Rc<Cell<Option<Pixels>>>,
    last_max_offset: Rc<Cell<Option<Pixels>>>,
}

#[derive(Clone, Default)]
struct UserMessageScrollViewport {
    scroll_handle: ScrollHandle,
    scrollbar: Rc<ScrollbarState>,
}

impl Default for ActivityScrollViewport {
    fn default() -> Self {
        Self {
            scroll_handle: ScrollHandle::new(),
            scrollbar: ScrollbarState::new(),
            follow_tail: Rc::new(Cell::new(true)),
            last_scrolled: Rc::new(Cell::new(None)),
            last_max_offset: Rc::new(Cell::new(None)),
        }
    }
}

pub struct Waku {
    /// Owns the headless provider process for exactly as long as the desktop
    /// app entity. Debug builds can replace it independently after a rebuild;
    /// all live driver handles below are lightweight RPC proxies.
    daemon: waku_client::DaemonSupervisor,
    /// Cached once at construction for the Daemon settings connection URL;
    /// rendering must not query account or network configuration.
    daemon_hostname: String,
    /// Session details currently being fetched from the daemon. Sidebar rows
    /// stay usable while the selected transcript hydrates asynchronously.
    session_hydrations: HashSet<Uuid>,
    /// Selection is committed only after this target's transcript arrives, so
    /// the currently visible task stays intact during daemon latency.
    pending_session_activation: Option<PendingSessionActivation>,
    state: PersistedState,
    store: StateStore,
    /// Cached before rendering so path labels can abbreviate the home prefix
    /// without consulting the environment or account database in a frame.
    home_directory: Option<PathBuf>,
    composer: Entity<ComposerInput>,
    user_input_answer: Entity<TextInput>,
    /// Drafts are independent of transcript persistence: started tasks key by
    /// session id, while blank New Task pages key by project id.
    composer_drafts: ComposerDrafts,
    composer_draft_store: ComposerDraftStore,
    composer_draft_save_generation: u64,
    command_palette: command_palette::CommandPaletteUi,
    task_switcher: task_switcher::TaskSwitcherUi,
    credential_editor: Option<credential_enrollment::EnrollmentEditor>,
    credential_submissions: HashMap<Uuid, (String, String)>,
    model_search: Entity<TextInput>,
    settings_search: Entity<TextInput>,
    daemon_port_input: Entity<TextInput>,
    daemon_origins_input: Entity<TextInput>,
    daemon_reconfigure_pending: bool,
    daemon_token_revealed: bool,
    server_connection: server_connection::ServerConnectionUi,
    settings_focus: FocusHandle,
    onboarding_add_project_focus: FocusHandle,
    onboarding_projectless_focus: FocusHandle,
    /// Mirror of Sparkle's persisted automatic-check setting. Refreshed when
    /// settings opens and on toggle, so frames never read user defaults —
    /// that lookup can reach cfprefsd.
    automatic_updates_enabled: bool,
    updater_status: crate::updater::UpdateStatus,
    updater_button_focus: FocusHandle,
    updater_button_hovered: bool,
    updater_button_focused: bool,
    updater_button_width: Rc<Cell<f32>>,
    updater_button_label_reveal: Rc<Cell<f32>>,
    updater_button_animation_from_width: f32,
    updater_button_animation_from_reveal: f32,
    updater_button_animation_generation: u64,
    probes: Vec<ProviderProbe>,
    provider_probe_tx: Sender<ProviderProbe>,
    provider_probe_events: Receiver<ProviderProbe>,
    provider_model_discoveries: HashSet<ProviderKind>,
    provider_model_discoveries_pending: HashSet<ProviderKind>,
    /// CLI version per provider, probed off-thread. Missing key means the
    /// probe has not answered yet; `None` means it ran and found nothing.
    provider_versions: HashMap<ProviderKind, Option<String>>,
    provider_version_tx: Sender<(ProviderKind, Option<String>)>,
    provider_version_events: Receiver<(ProviderKind, Option<String>)>,
    /// Providers with a version probe in flight, so a re-detect cannot stack
    /// a second subprocess on one that has not answered.
    provider_version_probes_pending: HashSet<ProviderKind>,
    /// Fast provider detection results from the daemon, including its cached
    /// model catalog. Live discovery revalidates these probes afterward.
    provider_detection_tx: Sender<ProviderProbe>,
    provider_detection_events: Receiver<ProviderProbe>,
    /// Providers the running re-detection has not answered for yet; empty
    /// means no re-detection is in flight.
    provider_detection_remaining: usize,
    /// When provider detection last completed, for the page's "Checked" label.
    provider_detection_checked_at: Option<Instant>,
    /// The provider row expanded on the Providers page, if any. The binary
    /// override input below edits this provider's entry.
    expanded_provider_settings: Option<ProviderKind>,
    provider_path_input: Entity<TextInput>,
    deerflow_settings: deerflow_settings::DeerFlowSettings,
    search_plugins: search_plugins::SearchPlugins,
    channel_settings: channels::ChannelSettings,
    schedule_page: schedules::SchedulePage,
    schedule_inbox: schedules::ScheduleNotificationInbox,
    bot: bot::Bot,
    workspace_page: WorkspacePage,
    team_workbench: team::TeamWorkbench,
    deerflow_approval_states: HashMap<Uuid, String>,
    pending_deerflow_approvals: HashMap<Uuid, deerflow_approval::PendingApproval>,
    computer_permissions: ComputerPermissions,
    computer_permission_tx: Sender<Result<ComputerPermissions, String>>,
    computer_permission_events: Receiver<Result<ComputerPermissions, String>>,
    computer_permission_request_pending: bool,
    computer_use_app_icons: RefCell<HashMap<String, Option<std::sync::Arc<gpui::Image>>>>,
    computer_use_app_icon_loads: RefCell<HashSet<String>>,
    /// Installed folder-capable apps for the header's "open project in"
    /// control, icons included, resolved once at launch on the background
    /// executor. Render only reads this; empty means not resolved yet (or
    /// nothing to offer) and hides the control.
    open_in_apps: Rc<Vec<crate::platform::ExternalApp>>,
    /// A rail choice overrides the current model's group until the picker reopens.
    model_picker_tab: Option<ModelPickerTab>,
    /// Keyboard cursor over the model picker's filtered rows. `None` means the
    /// keyboard has not moved yet, so `enter` takes the first row.
    model_picker_highlight: Option<usize>,
    model_picker_scroll: ScrollHandle,
    model_picker_tab_scroll: ScrollHandle,
    model_picker_scrollbar: Rc<ScrollbarState>,
    /// Focus for the picker's no-providers state. The panel takes focus on
    /// open so `escape` has a focused descendant to dispatch up from, and
    /// normally that is the filter field — which the empty state does not
    /// draw, so its one button holds focus instead.
    model_picker_empty_focus: FocusHandle,
    branch_search: Entity<TextInput>,
    branch_create_input: Entity<TextInput>,
    branch_picker_mode: BranchPickerMode,
    /// Keyboard cursor over the branch picker's enabled actions. Disabled
    /// rows remain visible but never enter this index.
    branch_picker_highlight: Option<usize>,
    branch_picker_list_state: ListState,
    branch_picker_row_cache: RefCell<Vec<crate::git_branch::BranchEntry>>,
    /// Git subprocess results per concrete workspace path. Render only reads
    /// this in-memory cache; misses are fulfilled on the background executor.
    branch_snapshots: QueryCache<PathBuf, Result<Option<BranchSnapshot>, String>>,
    /// Stale-while-revalidate value for the selected path, avoiding label
    /// flicker when app activation invalidates the query.
    visible_branch_snapshot: Option<(PathBuf, BranchSnapshot)>,
    branch_operation_pending: bool,
    /// Window-modal Git commit/push UI. Its repository snapshot is filled
    /// off-thread; frames only read this in-memory value.
    commit_dialog: Option<commit_dialog::CommitDialogState>,
    /// Sessions connecting for DeerFlow controls before the first prompt.
    idle_runtime_starts: HashSet<Uuid>,

    commit_operation: Option<commit_dialog::CommitOperationState>,
    /// Slash commands discovered per (provider, project root, CLI override).
    /// Filesystem and CLI probes live off the UI thread; frames read this cache.
    slash_commands: QueryCache<(ProviderKind, PathBuf, Option<String>), Vec<SlashCommand>>,
    /// The merged command list the autocomplete popup draws, and the key it
    /// was built for — a stale key means "no commands", never another
    /// provider's list.
    slash_command_index: Rc<Vec<SlashCommand>>,
    slash_command_index_key: Option<(ProviderKind, PathBuf, Option<String>)>,
    slash_command_index_loading: bool,
    /// Workspace file index per project root, for `@` mentions.
    mention_files: QueryCache<PathBuf, Vec<FileEntry>>,
    mention_file_index: Rc<Vec<FileEntry>>,
    mention_file_index_path: Option<PathBuf>,
    mention_file_index_loading: bool,
    /// Set when a driver reports its command registry mid-drain; the drain
    /// has no `Context` to rebuild the drawn index itself.
    composer_sources_stale: bool,
    composer_autocomplete: autocomplete::AutocompleteUi,
    /// Files dropped onto the composer, drawn as chips above the input and
    /// drained into the next submission.
    composer_attachments: Vec<ComposerAttachment>,
    /// Window-modal expansion of an image attachment. The path is already
    /// cached attachment metadata; render never probes the filesystem.
    image_preview: Option<image_preview::ImagePreviewState>,
    image_preview_generation: u64,
    mermaid_preview: Option<crate::md::mermaid_viewer::Preview>,
    /// In-memory GPUI images for daemon-owned bytes. A missing entry schedules
    /// one background fetch only when a visible row asks to render it; the
    /// desktop never creates another attachment file.
    remote_images: RefCell<HashMap<String, RemoteImageState>>,
    /// Coalesced edge trigger for provider and background result queues. The
    /// payloads stay in their typed channels; this channel only wakes the UI.
    event_wake_tx: smol::channel::Sender<()>,
    task_state_sync_tx: Sender<Result<RemoteTaskStateSnapshot, String>>,
    task_state_sync_events: Receiver<Result<RemoteTaskStateSnapshot, String>>,
    schedule_event_tx: Sender<serde_json::Value>,
    schedule_events: Receiver<serde_json::Value>,
    local_recovery_notice_visible: bool,
    local_action_notice: Option<(Uuid, &'static str)>,
    retry_local_draft_save: bool,
    retry_local_state_save: bool,
    queues_waiting_for_connection: HashSet<Uuid>,
    runtimes: HashMap<Uuid, SessionRuntime>,
    runtime_attach_pending: HashSet<Uuid>,
    runtime_attach_misses: HashMap<Uuid, u8>,
    /// Provider-neutral session work which may remain live after a turn ends.
    /// Runtime-only by design: providers reconcile their authoritative state
    /// when the resident transport reconnects.
    background_work: HashMap<Uuid, BackgroundWorkRegistry>,
    deerflow_tasks: HashMap<Uuid, deerflow_tasks::TaskBrowser>,
    last_background_work_tick: Instant,
    /// Accepted submissions still creating their workspace/checkpoint, or an
    /// edited past message still rewinding its workspace and provider. The
    /// session is busy immediately, while the composer draws a spinner until
    /// the non-cancellable preparation is complete.
    submission_preparations: HashSet<Uuid>,
    /// First Escape press for the current turn. A matching second press stops
    /// the response; otherwise this returns to the ordinary Stop icon after a
    /// short timeout.
    escape_stop_confirmation: EscapeStopConfirmation,
    /// Response fork target per source session while its provider-native
    /// branch and Git checkpoint refs are being prepared off the UI thread.
    /// A source can have only one in flight because Pi temporarily changes
    /// its resident session while producing a branch.
    response_fork_preparations: HashMap<Uuid, usize>,
    /// Sessions whose just-settled turn should start the next queued
    /// follow-up. The request stays here until the ending checkpoint lands, so
    /// the next provider cannot edit the worktree while that snapshot is still
    /// being collected; it then reuses the runtime after the event drain has
    /// re-inserted it.
    pending_queue_drains: Vec<Uuid>,
    stream_state_dirty: bool,
    last_stream_save: Instant,
    /// User expansion overrides keyed by persisted transcript block index.
    activities_expanded: HashMap<usize, bool>,
    /// Per-item disclosure overrides. Reasoning starts open while live; tool
    /// details start closed, so the stored bool must preserve either choice.
    expanded_activity_items: HashMap<Uuid, bool>,
    /// Settled turns whose folded work the user has reopened.
    expanded_turns: HashSet<Uuid>,
    /// Per-response file cards the user expanded beyond their three-file
    /// preview. Runtime-only, like the other transcript disclosures.
    expanded_changed_files: HashSet<Uuid>,
    /// Stable focus identities for controls inside virtualized transcript and
    /// diff rows. Recreating a handle on every row build would drop keyboard
    /// focus whenever GPUI re-renders the list.
    transcript_control_focuses: RefCell<HashMap<String, FocusHandle>>,
    session_navigation: SessionNavigation,
    /// Sidebar task currently showing its inline rename field.
    session_rename: Option<Uuid>,
    /// One stable field reused across sidebar rows so virtualization never
    /// replaces the focused editor while a rename is in progress.
    session_rename_input: Entity<TextInput>,
    /// Groups the user has folded in either sidebar view. This is
    /// intentionally runtime-only, like transcript disclosure state.
    sidebar_collapsed_groups: HashSet<SidebarGroup>,
    /// Number of older sessions revealed inside each project section. This is
    /// runtime-only so every launch starts with the recent three-day view.
    sidebar_project_reveal_counts: HashMap<SidebarGroup, usize>,
    /// Stable keyboard focus for each virtualized sidebar group header and
    /// its hover-revealed New Task control.
    sidebar_group_header_focuses: RefCell<HashMap<SidebarGroup, FocusHandle>>,
    sidebar_group_compose_focuses: RefCell<HashMap<SidebarGroup, FocusHandle>>,
    /// Stable keyboard focus for each virtualized project-history reveal row.
    sidebar_show_more_focuses: RefCell<HashMap<SidebarGroup, FocusHandle>>,
    sidebar_visible: bool,
    sidebar_width: f32,
    right_panel_visible: bool,
    right_panel_width: f32,
    /// The show/hide slide each panel is in the middle of, if any. Driven by
    /// hand from `render` (see [`motion::WidthTween`]) because the width these
    /// produce is what the transcript column between them is laid out against.
    sidebar_slide: Option<motion::WidthTween>,
    right_panel_slide: Option<motion::WidthTween>,
    /// Width each panel actually occupied in the last frame — where a toggle
    /// starts its slide from, and what the transcript measures itself against
    /// while one is running.
    sidebar_rendered_width: f32,
    right_panel_rendered_width: f32,
    fps_counter_visible: bool,
    panel_resize_drag: Option<PanelResizeDrag>,
    /// Window-relative PiP position, independent of incoming preview frames.
    computer_use_preview_position: Option<gpui::Point<Pixels>>,
    right_panel_session_states: HashMap<Uuid, RightPanelSessionState>,
    right_panel_surfaces: Vec<RightPanelSurface>,
    right_panel_active_surface: Option<usize>,
    right_panel_tabs_scroll_handle: ScrollHandle,
    right_panel_files_scroll_handle: ScrollHandle,
    right_panel_files_scrollbar: Rc<ScrollbarState>,
    right_panel_diff_filter: Entity<TextInput>,
    /// Unified diff rows and changed-file tree rows are independently
    /// virtualized. Large generated patches stay proportional to what is on
    /// screen rather than the size of the repository change.
    right_panel_diff_list_state: ListState,
    right_panel_diff_scrollbar: Rc<ScrollbarState>,
    /// Selection spans and visible glyph geometry for the Review surface.
    /// Kept separate from the transcript because both surfaces paint at once.
    right_panel_diff_selection: TranscriptSelection,
    right_panel_diff_tree_list_state: ListState,
    right_panel_diff_tree_scrollbar: Rc<ScrollbarState>,
    right_panel_editor_scroll_handle: ScrollHandle,
    right_panel_editor_scrollbar: Rc<ScrollbarState>,
    /// Rendered-markdown preview of the visible file editor, cached per path
    /// and revision so unchanged frames skip full-document equality checks.
    file_preview_markdown: RefCell<Option<CachedFileMarkdown>>,
    file_preview_selection: TranscriptSelection,
    file_preview_list_state: ListState,
    file_preview_scrollbar: Rc<ScrollbarState>,
    right_panel_pending_tab_reveal: Option<usize>,
    right_panel_pending_terminal_focus: Option<Uuid>,
    right_panel_expanded_paths: HashSet<PathBuf>,
    right_panel_files_selected_path: Option<String>,
    right_panel_file_tree_width: f32,
    right_panel_file_editors: HashMap<String, RightPanelFileEditor>,
    right_panel_image_revision: u64,
    /// Find-and-replace over the visible file editor. Created on first use of
    /// the primary find shortcut and kept for the window's lifetime so the
    /// query and toggles survive closing the bar; `open` says whether it shows.
    file_search: Option<file_search::FileSearch>,
    right_panel_diff_source: ReviewDiffSource,
    right_panel_diff_snapshot: Option<Arc<ReviewDiffSnapshot>>,
    right_panel_diff_loading: bool,
    right_panel_diff_error: Option<String>,
    right_panel_diff_generation: u64,
    right_panel_diff_selected_file: Option<usize>,
    right_panel_diff_expanded_paths: HashSet<String>,
    right_panel_diff_tree_rows: RefCell<Vec<right_panel::ReviewDiffTreeRow>>,
    right_panel_diff_tree_cursor: Option<usize>,
    /// The working tree as currently drawn. Held so a refresh can redraw the
    /// previous listing instead of blanking the panel.
    right_panel_working_tree: Vec<right_panel::WorkingTreeEntry>,
    published_request: Option<Uuid>,
    pending_tree_reveal: Option<String>,
    /// Working tree per project path. Walking it is filesystem I/O and must
    /// never happen in a frame.
    working_trees: QueryCache<PathBuf, Vec<right_panel::WorkingTreeEntry>>,
    /// Set when a turn finishes; the drain loop drops the workspace queries,
    /// since the event handler has no `Context` to refresh them itself.
    workspace_queries_stale: bool,
    right_panel_terminals: HashMap<Uuid, Entity<TerminalView>>,
    right_panel_browsers: HashMap<Uuid, Entity<BrowserView>>,
    /// Browsers load asynchronously and can reload after a panel tab closes.
    browser_html_copies: Vec<tempfile::TempPath>,
    /// A Browser surface was just opened; the next right panel render moves
    /// focus into its address bar.
    right_panel_pending_browser_focus: Option<Uuid>,
    /// GPUI is compositing deferred draws on a plane above native views, so
    /// menus render over the live webview and no snapshot occlusion is needed.
    /// When the overlay could not be enabled, the browser falls back to
    /// swapping in frozen page pixels while an overlay is open.
    scene_overlay_enabled: bool,
    settings_page: Option<SettingsPage>,
    /// The Skills page's library snapshot, scanned off-thread. Frames read
    /// only this; `None` means the first scan has not landed yet.
    skills_catalog: Option<Rc<crate::skills::SkillsCatalog>>,
    /// Bumped per scan; a result from a superseded scan is discarded.
    skills_scan_generation: u64,
    skills_scan_pending: bool,
    /// When the current catalog landed, for the reopen-staleness check.
    skills_scanned_at: Option<Instant>,
    /// Filter query over the Skills page's rows.
    skills_search: Entity<TextInput>,
    /// Virtualized list over the filtered skill rows.
    skills_list_state: ListState,
    skills_scrollbar: Rc<ScrollbarState>,
    /// The rows the list currently draws — sections and catalog indices —
    /// refreshed once per frame rather than per row.
    skills_rows: RefCell<Vec<skills_page::SkillsRow>>,
    /// The skill directory the detail pane shows. `None` falls back to the
    /// first visible row, so the pane never opens empty.
    skills_selected: Option<PathBuf>,
    /// Parsed markdown for the selected skill's document, keyed by the skill
    /// directory it was built from. One entry: only one detail shows at once.
    skills_detail_markdown: RefCell<Option<(PathBuf, MarkdownView)>>,
    /// Text selection over the detail pane's rendered document. Its own
    /// registry, like the toast's, so it can never join a drag to another
    /// surface's text.
    skills_selection: TranscriptSelection,
    /// Scroll position of the detail pane, tracked so it can draw a
    /// scrollbar and land at the top when the selection moves.
    skills_detail_scroll: ScrollHandle,
    skills_detail_scrollbar: Rc<ScrollbarState>,
    /// Source the list is narrowed to; `None` shows every ecosystem.
    skills_source_filter: Option<crate::skills::SkillSource>,
    /// The skill directory whose delete button is armed for its confirming
    /// second click.
    skills_delete_arming: Option<PathBuf>,
    /// Scroll position of the settings content column, tracked so the pane
    /// can draw a scrollbar and mark the titlebar boundary once content
    /// slides under it.
    settings_scroll: ScrollHandle,
    settings_scrollbar: Rc<ScrollbarState>,
    header_drag_armed: bool,
    toast: Option<ToastState>,
    toast_generation: u64,
    copied_control_feedback: HashMap<String, u64>,
    copied_control_generation: u64,
    copied_message_feedback: HashMap<Uuid, u64>,
    copied_message_generation: u64,
    copied_activity_feedback: HashMap<(Uuid, ActivityDisclosureSectionKind), u64>,
    copied_activity_generation: u64,
    message_edit: Option<MessageEdit>,
    transcript_rows: ListState,
    /// Active turns use top alignment so row remeasurement cannot invoke the
    /// bottom-aligned list's implicit pin and displace the sent-message anchor.
    anchored_transcript_rows: ListState,
    /// The two sidebar sections keep independent viewports even while unmounted.
    sidebar_lists: sidebar::SidebarLists,
    /// Branch labels for ordinary local project paths, resolved together on a
    /// background executor so sidebar rows only read memory.
    sidebar_branch_labels: RefCell<HashMap<PathBuf, SharedString>>,
    sidebar_branch_scan_fingerprint: Cell<Option<u64>>,
    sidebar_branch_scan_generation: Cell<u64>,
    transcript_row_kinds: RefCell<Vec<TranscriptRowKind>>,
    /// Fingerprint of the transcript inputs `transcript_row_kinds` was folded
    /// from, so an unchanged transcript costs nothing on a frame. `None` until
    /// the first fold. See `transcript_rows_fingerprint`.
    transcript_row_kinds_fingerprint: Cell<Option<u64>>,
    /// The navigation rail's turn list, shared by `Rc` so a frame hands the
    /// rail a pointer instead of re-extracting every turn's snippets. Rebuilt
    /// by `navigation_turns` when the row-kinds fingerprint moves.
    transcript_navigation_turns: RefCell<Rc<Vec<TranscriptNavigationTurn>>>,
    /// The row-kinds fingerprint `transcript_navigation_turns` was built from.
    transcript_navigation_turns_fingerprint: Cell<Option<u64>>,
    /// Response-footer copy content and completion time per message index,
    /// rebuilt when the row-kinds fingerprint moves. The row builder asks for
    /// every visible row on every frame, and the underlying turn walk and
    /// answer join are O(session). Footers exist only for settled turns,
    /// whose parts are immutable, and settling moves the fingerprint.
    assistant_footer_cache: RefCell<HashMap<usize, (Option<SharedString>, Option<u64>)>>,
    /// The row-kinds fingerprint `assistant_footer_cache` was built under.
    assistant_footer_fingerprint: Cell<Option<u64>>,
    /// The response row currently under the pointer. Response footers are
    /// separate virtual-list rows, so GPUI's ancestor-scoped `group_hover`
    /// cannot reveal them when a sibling response row is hovered.
    hovered_response_row: Option<(Uuid, TranscriptRowKind)>,
    /// Checkpoint-ref existence per (session, retained turn count), filled by
    /// `prefetch_checkpoint_refs` on the background executor. Rows read only
    /// this cache: resolving a ref forks a `git` subprocess, which must stay
    /// off the frame path.
    checkpoint_ref_cache: RefCell<HashMap<(Uuid, usize), bool>>,
    /// Bumped whenever checkpoint refs may have changed. A prefetch launched
    /// under an older generation is stale and discarded on arrival.
    checkpoint_ref_generation: Cell<u64>,
    /// The (session, generation) the latest scheduled prefetch covers.
    checkpoint_ref_prefetch: Cell<Option<(Uuid, u64)>>,
    /// Turn checkpoints asked for but not started yet.
    ///
    /// `capture_turn` is upwards of ten `git` invocations, one of them a
    /// `git add -A` over the whole worktree, and the driver-event drain that
    /// asks for it shares the UI thread with rendering. Requests queue here and
    /// `start_pending_checkpoint_captures` runs them on the background executor.
    pending_checkpoint_captures: Vec<PendingCheckpointCapture>,
    /// The (session, turn) captures currently running, so a repeated request —
    /// a turn that finishes while its own capture is still going — does not
    /// fork a second `git add -A` over the same worktree.
    checkpoint_captures_in_flight: HashSet<(Uuid, usize)>,
    /// Clock for the idle-session sweep, so the check costs one comparison per
    /// frame instead of a scan.
    last_idle_session_sweep: Instant,
    transcript_anchor: Cell<Option<TranscriptAnchor>>,
    transcript_anchor_end_space: Rc<Cell<Pixels>>,
    transcript_anchor_following: Rc<Cell<bool>>,
    /// A wheel scroll has landed and where it came to rest is not classified
    /// yet. The first frame that can measure the tail consumes this and
    /// re-engages following when the reader scrolled back onto it; a frame that
    /// cannot measure the tail leaves it set, so a stream remeasure cannot
    /// swallow the re-engage.
    transcript_tail_recheck: Rc<Cell<bool>>,
    transcript_is_scrolled: Rc<Cell<bool>>,
    /// Last decided visibility of the scroll-to-tail affordance. The tail's
    /// position is unknowable on the frames a stream commit remeasures it, and
    /// those arrive at commit cadence — deciding "show" from that silence
    /// strobes the button against the frames in between.
    transcript_scroll_to_bottom_visible: Cell<bool>,
    /// Whether the transcript's scrollbar thumb was held at the last frame, so
    /// render can notice a drag starting and ending.
    transcript_scrollbar_dragging: Cell<bool>,
    transcript_layout_width: Cell<Pixels>,
    /// Parsed markdown per assistant message, keeping each response's
    /// incremental parse and flattened blocks alive across frames.
    message_markdown: RefCell<HashMap<Uuid, MarkdownView>>,
    /// Stable offsets for capped user bubbles, including across virtualized row rebuilds.
    user_message_viewports: RefCell<HashMap<Uuid, UserMessageScrollViewport>>,
    /// Parsed markdown for reasoning activities, keyed by stable activity id.
    activity_markdown: RefCell<HashMap<Uuid, MarkdownView>>,
    /// Byte offsets live reasoning peeks render from, slid forward as the
    /// thought grows; see `live_reasoning_window_start`.
    reasoning_window_starts: RefCell<HashMap<Uuid, usize>>,
    /// Independent capped viewports for expanded thoughts and command output.
    /// Keeping these stable preserves scroll position through virtualization.
    activity_scroll_viewports: RefCell<HashMap<Uuid, ActivityScrollViewport>>,
    /// Positioned, syntax-tokenized diff rows for expanded file-change
    /// activities. Built once when the activity is expanded and dropped when it
    /// collapses or its changes are replaced, so a frame only indexes rows.
    activity_diffs: RefCell<HashMap<Uuid, Rc<activity_diff::Diff>>>,
    /// Viewports for those diffs. Separate from `activity_scroll_viewports`
    /// because a failed edit shows both its diff and the error it returned.
    activity_diff_viewports: RefCell<HashMap<Uuid, ActivityScrollViewport>>,
    /// One allocation for every transcript markdown context to share. The
    /// callback knows about the active workspace; the renderer deliberately
    /// does not.
    markdown_link_handler: md::render::LinkHandler,
    /// Transcript-wide text selection, spanning messages and tool output.
    transcript_selection: TranscriptSelection,
    /// Programmatic focus for the transcript canvas. Clicking the transcript
    /// moves focus here so the shared find action can distinguish it from the
    /// right-panel file editor without putting the canvas in the tab order.
    transcript_focus: FocusHandle,
    /// Find-in-page state for the selected transcript, created lazily on the
    /// first primary-modifier F press.
    transcript_search: Option<transcript_search::TranscriptSearch>,
    /// Independent selection for the transient toast message. Keeping it out
    /// of the transcript registry prevents an overlay from joining a drag to
    /// whatever happens to be painted beneath it.
    toast_selection: TranscriptSelection,
    transcript_scrollbar: Rc<ScrollbarState>,
    /// Every menu site in the app, keyed by a stable id. Handles are created on
    /// first use and live as long as the window.
    menus: RefCell<HashMap<SharedString, ContextMenuHandle>>,
    navigation_rail: Entity<ConversationNavigationRail>,
    navigation_rail_reset_generation: Cell<u64>,
    /// Cached islands of the root view; see [`WakuPane`].
    sidebar_pane: Entity<WakuPane>,
    transcript_pane: Entity<WakuPane>,
    right_panel_pane: Entity<WakuPane>,
    /// The unix second the pending time-label wake-up targets, or `None` when
    /// none is armed. See `schedule_time_label_wake`.
    time_label_wake: Cell<Option<u64>>,
    /// Bumped per (re)arm so a superseded wake-up discards itself.
    time_label_wake_generation: Cell<u64>,
    /// Live frames-per-second measurement for the header counter.
    fps_last_frame: Instant,
    fps_frame_count: u64,
    fps_value: u32,
}

mod activity_diff;
mod autocomplete;
mod background_work;
mod branches;
mod cancel_drain;
mod bot;
mod channels;
#[cfg(all(test, target_os = "windows"))]
mod settings_test_daemon;
mod command_palette;
mod commit_dialog;
mod components;
mod composer;
mod deerflow_approval;
mod deerflow_settings;
mod deerflow_tasks;
mod drafts;
mod file_search;
mod credential_enrollment;
mod image_preview;
mod render;
mod right_panel;
mod workspace_image;
mod runtime;
mod schedules;
mod search_plugins;
mod server_connection;
mod sessions;
mod settings;
mod sidebar;
mod skills_page;
mod streaming;
mod task_switcher;
mod team;
mod transcript;
mod transcript_diagnostics;
mod transcript_search;
mod transcript_view;
mod usage_meter;
mod window_chrome;

pub use autocomplete::init as init_composer_autocomplete;
use background_work::{
    BackgroundWorkRegistry, work_kind_icon, work_status_color, work_status_label,
};
pub use command_palette::init as init_command_palette;
pub use commit_dialog::init as init_commit_dialog_keys;
pub(crate) use deerflow_settings::start_model_catalog_maintenance;
use components::*;
pub use image_preview::init as init_image_preview_keys;
pub use settings::init as init_settings_keys;
pub use sidebar::init as init_sidebar_keys;
use sidebar::SidebarGroup;
pub use skills_page::init as init_skills_keys;
use streaming::*;
use transcript::*;
use transcript_diagnostics::transcript_text;
use transcript_view::ConversationNavigationRail;

/// Collapse provider- or page-supplied text into a label that cannot contain
/// hard line breaks. GPUI's `truncate()` prevents wrapping, but explicit
/// newlines still produce multiple visual lines.
fn single_line_label(text: &str) -> String {
    text.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// Seconds until any session's time label next changes value, or `None` when
/// no label is on the clock at all. A running turn's elapsed counter moves
/// every second; a settled reply's "5m"/"3h"/"2d" moves only at its unit
/// boundary, so the wake-up this feeds gets rarer as the history ages.
pub(super) fn next_time_label_change(sessions: &[AgentSession], now: u64) -> Option<u64> {
    let mut next: Option<u64> = None;
    for session in sessions {
        if session.is_busy()
            && session
                .turns
                .last()
                .is_some_and(|turn| turn.status == TurnStatus::Running)
        {
            return Some(1);
        }
        if let Some(last_reply_at) = session.last_reply_at {
            let elapsed = now.saturating_sub(last_reply_at);
            let step = match elapsed {
                0..=3_599 => 60,
                3_600..=86_399 => 3_600,
                _ => 86_400,
            };
            let remaining = (step - elapsed % step).max(1);
            next = Some(next.map_or(remaining, |next| next.min(remaining)));
        }
    }
    next
}

fn migrate_legacy_projectless_projects(
    state: &mut PersistedState,
    workspace: &waku_client::WorkspaceClient,
) -> (bool, Option<anyhow::Error>) {
    let legacy_indices = state
        .projects
        .iter()
        .enumerate()
        .filter_map(|(index, project)| {
            crate::projectless::needs_migration(&project.path).then_some(index)
        })
        .collect::<Vec<_>>();
    if legacy_indices.is_empty() {
        return (false, None);
    }

    let mut changed = false;
    for index in legacy_indices {
        let path = state.projects[index].path.clone();
        let response = workspace
            .request(waku_client::WorkspaceOperation::MigrateProjectlessWorkspace { path });
        let cwd = match response {
            Ok(waku_client::WorkspaceResult::ProjectlessWorkspace { cwd }) => cwd,
            Ok(_) => {
                return (
                    changed,
                    Some(anyhow::anyhow!(
                        "the daemon returned an invalid projectless response"
                    )),
                );
            }
            Err(error) => return (changed, Some(error)),
        };
        state.projects[index].name = Project::PROJECTLESS_NAME.to_owned();
        state.projects[index].path = cwd;
        changed = true;
    }
    (changed, None)
}

impl Waku {
    fn updater_button_expanded(&self) -> bool {
        self.updater_button_hovered || self.updater_button_focused
    }

    fn begin_updater_button_animation(&mut self, cx: &mut Context<Self>) {
        self.updater_button_animation_from_width = self.updater_button_width.get();
        self.updater_button_animation_from_reveal = self.updater_button_label_reveal.get();
        self.updater_button_animation_generation = self
            .updater_button_animation_generation
            .wrapping_add(1)
            .max(1);
        cx.notify();
    }

    fn set_updater_button_hovered(&mut self, hovered: bool, cx: &mut Context<Self>) {
        if self.updater_button_hovered == hovered {
            return;
        }
        let was_expanded = self.updater_button_expanded();
        self.updater_button_hovered = hovered;
        if was_expanded != self.updater_button_expanded() {
            self.begin_updater_button_animation(cx);
        }
    }

    fn set_updater_button_focused(&mut self, focused: bool, cx: &mut Context<Self>) {
        if self.updater_button_focused == focused {
            return;
        }
        let was_expanded = self.updater_button_expanded();
        self.updater_button_focused = focused;
        if was_expanded != self.updater_button_expanded() {
            self.begin_updater_button_animation(cx);
        }
    }

    fn reset_updater_button_animation(&mut self) {
        self.updater_button_hovered = false;
        self.updater_button_focused = false;
        self.updater_button_width
            .set(UPDATER_BUTTON_COLLAPSED_WIDTH);
        self.updater_button_label_reveal.set(0.0);
        self.updater_button_animation_from_width = UPDATER_BUTTON_COLLAPSED_WIDTH;
        self.updater_button_animation_from_reveal = 0.0;
        self.updater_button_animation_generation = 0;
    }

    fn handle_updater_event(
        &mut self,
        event: crate::updater::UpdaterEvent,
        cx: &mut Context<Self>,
    ) {
        match event {
            crate::updater::UpdaterEvent::StatusChanged(status) => {
                self.updater_status = status;
                self.reset_updater_button_animation();
            }
            crate::updater::UpdaterEvent::UpToDate => {
                self.updater_status = crate::updater::UpdateStatus::Idle;
                self.reset_updater_button_animation();
                self.show_success_toast(tr!("updater.up_to_date"));
            }
            crate::updater::UpdaterEvent::Failed(error) => {
                self.updater_status = crate::updater::UpdateStatus::Idle;
                self.reset_updater_button_animation();
                self.show_toast(tr!("updater.failed", error = error));
            }
            #[cfg(target_os = "linux")]
            crate::updater::UpdaterEvent::QuitAndInstall => {
                // The helper has already validated both prefixes and now
                // waits for GPUI's normal asynchronous quit hooks to finish
                // saving drafts and window state before it swaps them.
                cx.quit();
            }
        }
        cx.notify();
    }

    pub(super) fn show_toast(&mut self, message: impl Into<String>) {
        self.show_toast_with_tone(message, ToastTone::Alert);
    }

    pub(super) fn show_success_toast(&mut self, message: impl Into<String>) {
        self.show_toast_with_tone(message, ToastTone::Success);
    }

    fn show_toast_with_tone(&mut self, message: impl Into<String>, tone: ToastTone) {
        self.toast_selection.selection.borrow_mut().clear();
        self.toast_selection.registry.borrow_mut().clear();
        self.toast_generation = self.toast_generation.wrapping_add(1);
        self.toast = Some(ToastState {
            message: message.into(),
            tone,
            id: self.toast_generation,
            timer_generation: self.toast_generation,
            duration_remaining: DEFAULT_TOAST_DURATION,
            timer_started: None,
            hovered: false,
        });
    }

    /// Arm one wake-up for the moment a time-derived label next changes —
    /// the sidebar's relative reply times and every "Working for Ns" elapsed.
    ///
    /// There is deliberately no standing timer. Render calls this each frame;
    /// while the scheduled instant is unchanged it is a `Cell` comparison and
    /// nothing spawns. The timer fires exactly when a visible label rolls to
    /// its next value, notifies once, and the frame that draws the new value
    /// arms the next boundary. An idle window with hour-old sessions wakes
    /// once an hour; with nothing to show it wakes never. (T3 Code's
    /// equivalent is one minute-aligned interval gated on subscribers; label
    /// boundaries make even that unnecessary.) A busy session pins the chain
    /// to one-second steps — that is what keeps its elapsed counters moving
    /// under reduce-motion, where the pulse animations that normally drive
    /// frames are suppressed, and while a background turn sits between
    /// stream events.
    fn schedule_time_label_wake(&self, cx: &mut Context<Self>) {
        let now = unix_time();
        let target = next_time_label_change(&self.state.sessions, now).map(|seconds| now + seconds);
        if self.time_label_wake.get() == target {
            return;
        }
        self.time_label_wake.set(target);
        let generation = self.time_label_wake_generation.get().wrapping_add(1);
        self.time_label_wake_generation.set(generation);
        let Some(target) = target else {
            return;
        };
        cx.spawn(async move |this, cx| {
            let delay = target.saturating_sub(unix_time()).max(1);
            cx.background_executor()
                .timer(Duration::from_secs(delay))
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.time_label_wake_generation.get() != generation {
                    return;
                }
                // Consumed: the notified frame re-arms the next boundary.
                this.time_label_wake.set(None);
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn hide_toast(&mut self) {
        if self.toast.take().is_some() {
            self.toast_selection.selection.borrow_mut().clear();
            self.toast_selection.registry.borrow_mut().clear();
            // Detached timers are deliberately cheap, but their generation
            // must stop them from dismissing a newer toast.
            self.toast_generation = self.toast_generation.wrapping_add(1);
        }
    }

    fn start_toast_dismiss_timer(&mut self, cx: &mut Context<Self>) {
        let Some(toast) = self.toast.as_mut() else {
            return;
        };
        if toast.hovered || toast.timer_started.is_some() {
            return;
        }

        let duration = toast.duration_remaining;
        let generation = toast.timer_generation;
        toast.timer_started = Some(Instant::now());
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(duration).await;
            let _ = this.update(cx, |this, cx| {
                if this
                    .toast
                    .as_ref()
                    .is_some_and(|toast| toast.timer_generation == generation && !toast.hovered)
                {
                    this.hide_toast();
                    cx.notify();
                }
            });
        })
        .detach();
    }

    fn set_toast_hovered(&mut self, hovered: bool, cx: &mut Context<Self>) {
        let Some(toast) = self.toast.as_ref() else {
            return;
        };
        if toast.hovered == hovered {
            return;
        }

        self.toast_generation = self.toast_generation.wrapping_add(1);
        let generation = self.toast_generation;
        let toast = self.toast.as_mut().expect("toast checked above");
        toast.timer_generation = generation;
        toast.hovered = hovered;
        if hovered {
            if let Some(started) = toast.timer_started.take() {
                toast.duration_remaining =
                    paused_toast_duration(toast.duration_remaining, started.elapsed());
            }
        } else {
            toast.timer_started = None;
            self.start_toast_dismiss_timer(cx);
        }
    }

    pub fn new(
        window: &mut Window,
        cx: &mut App,
        daemon: waku_client::DaemonSupervisor,
    ) -> Entity<Self> {
        let (entity, startup_live_session_ids) = Self::build_window(window, cx, daemon);
        // Launch discovery and synchronization once there is a view to notify.
        entity.update(cx, |this, cx| {
            this.restart_task_state_sync();
            this.restart_schedule_event_sync();
            this.auto_start_deerflow(cx);
            if this.daemon.is_remote() {
                this.refresh_bot(cx);
            }
            for session_id in startup_live_session_ids {
                this.start_runtime_attachment(session_id, cx);
            }
            this.start_pending_checkpoint_captures(cx);
            // Prefetch command and file completions for the first prompt.
            this.refresh_composer_sources(cx);
            // Provider detection starts model and version discovery for installed CLIs.
            this.refresh_provider_detection(None);
            // Populate Skills settings and the "open project in app" menu before they open.
            this.ensure_skills_catalog(false, cx);
            this.detect_open_in_apps(cx);
        });
        entity
    }

    fn build_window(
        window: &mut Window,
        cx: &mut App,
        daemon: waku_client::DaemonSupervisor,
    ) -> (Entity<Self>, Vec<Uuid>) {
        let cwd = std::env::current_dir().unwrap_or_else(|_| PathBuf::from("."));
        let store = StateStore::remote(daemon.clone());
        let daemon_hostname = crate::daemon::local_hostname().unwrap_or_else(|| "this-mac".into());
        let composer_draft_store = ComposerDraftStore::remote(daemon.clone());
        let composer_drafts = composer_draft_store.load().unwrap_or_default();
        let mut state = store.load_or_fresh(cwd);
        let home_directory = crate::projectless::home_directory();
        state.apply_daemon_settings(daemon.settings());
        if let Err(error) = daemon.update_settings(state.daemon_settings()) {
            eprintln!("could not normalize daemon settings after migration: {error:#}");
        }
        crate::i18n::set_language(state.language);
        // Chrome text is authored in `sp` rems against the default UI font
        // size, so the window's rem size *is* the UI font size setting.
        window.set_rem_size(px(waku_client::persistence::sanitized_ui_font_size(
            state.ui_font_size,
        )));
        let composer = cx.new(|cx| ComposerInput::new(window, cx).padding_x(px(14.0), cx));
        let user_input_answer = cx
            .new(|cx| TextInput::new(window, cx).localized_placeholder("user_input.other_placeholder"));
        let command_palette_search = cx.new(|cx| {
            TextInput::new(window, cx)
                .clear_on_escape()
                .placeholder(tr!("command_palette.placeholder"))
        });
        let model_search = cx.new(|cx| {
            TextInput::new(window, cx)
                .clear_on_escape()
                .placeholder(tr!("input.search_models"))
        });
        let branch_search = cx.new(|cx| {
            TextInput::new(window, cx)
                .clear_on_escape()
                .placeholder(tr!("input.search_branches"))
        });
        let branch_create_input = cx.new(|cx| {
            TextInput::new(window, cx)
                .clear_on_escape()
                .placeholder(tr!("input.new_branch_name"))
        });
        let settings_search = cx.new(|cx| {
            TextInput::new(window, cx)
                .clear_on_escape()
                .placeholder(tr!("settings.search"))
        });
        let daemon_port = state.daemon_exposure.port.to_string();
        let daemon_origins = state.daemon_exposure.allowed_origins_text();
        let daemon_port_input = cx.new(|cx| {
            let mut input = TextInput::new(window, cx)
                .select_all_on_focus_click()
                .localized_placeholder("daemon.port_placeholder");
            input.set_content(daemon_port, cx);
            input
        });
        let daemon_origins_input = cx.new(|cx| {
            let mut input = TextInput::new(window, cx)
                .select_all_on_focus_click()
                .localized_placeholder("daemon.allowed_origins_placeholder");
            input.set_content(daemon_origins, cx);
            input
        });
        let server_connection = server_connection::ServerConnectionUi::new(window, cx);
        let skills_search = cx.new(|cx| {
            TextInput::new(window, cx)
                .clear_on_escape()
                .placeholder(tr!("skills.search"))
        });
        let session_rename_input = cx.new(|cx| TextInput::new(window, cx));
        let provider_path_input = cx.new(|cx| {
            TextInput::new(window, cx)
                .select_all_on_focus_click()
                .placeholder(tr!("input.detected_automatically"))
        });
        let deerflow_settings = deerflow_settings::DeerFlowSettings::new(window, cx);
        let search_plugins = search_plugins::SearchPlugins::new(window, cx);
        let channel_settings = channels::ChannelSettings::new(window, cx);
        let schedule_page = schedules::SchedulePage::new(window, cx);
        let team_workbench = team::TeamWorkbench::new(window, cx);
        let right_panel_diff_filter =
            cx.new(|cx| TextInput::new(window, cx).localized_placeholder("diff.filter_files"));
        let navigation_rail = cx.new(|_| ConversationNavigationRail::new());
        let sidebar_pane = WakuPane::new(Waku::sidebar_pane_content, cx);
        let transcript_pane = WakuPane::new(Waku::transcript_pane_content, cx);
        let right_panel_pane = WakuPane::new(Waku::right_panel_pane_content, cx);
        let workspace_client = waku_client::WorkspaceClient::new(daemon.client());
        let (projectless_migrated, projectless_migration_error) =
            migrate_legacy_projectless_projects(&mut state, &workspace_client);
        let projectless_save_error = projectless_migrated
            .then(|| store.save(&mut state).err())
            .flatten();
        let startup_toast = projectless_migration_error
            .map(|error| tr!("errors.move_projectless_task", error = error))
            .or_else(|| {
                projectless_save_error
                    .map(|error| tr!("errors.save_projectless_migration", error = error))
            });
        let sidebar_visible = state.sidebar_visible;
        let right_panel_visible = state.right_panel_visible;
        let sidebar_width = sanitize_panel_width(
            state.sidebar_width,
            DEFAULT_SIDEBAR_WIDTH,
            SIDEBAR_MIN_WIDTH,
            SIDEBAR_MAX_WIDTH,
        );
        let right_panel_width = sanitize_panel_width(
            state.right_panel_width,
            DEFAULT_RIGHT_PANEL_WIDTH,
            RIGHT_PANEL_MIN_WIDTH,
            RIGHT_PANEL_MAX_WIDTH,
        );
        state.sidebar_width = sidebar_width;
        state.right_panel_width = right_panel_width;
        // First launch has no persisted frame yet; seed from the freshly
        // opened window so an immediate zoom or fullscreen still has a
        // floating frame to restore to. The bounds observer keeps it current
        // from here.
        if state.window_state.is_none() {
            state.window_state = Some(persisted_window_state(
                window.bounds(),
                false,
                window.display(cx).and_then(|display| display.uuid().ok()),
            ));
        }
        crate::theme::apply_theme_preference(state.theme, window, cx);
        crate::platform::set_sidebar_material_width(window, sidebar_width);
        let project_paths = state
            .projects
            .iter()
            .map(|project| (project.id, project.path.clone()))
            .collect::<HashMap<_, _>>();
        let mut startup_live_session_ids = state
            .sessions
            .iter()
            .filter(|session| session.status.is_busy())
            .map(|session| session.id)
            .collect::<Vec<_>>();
        if let Some(selected) = state.selected_session
            && state
                .sessions
                .iter()
                .find(|session| session.id == selected)
                .is_some_and(AgentSession::has_started)
            && !startup_live_session_ids.contains(&selected)
        {
            startup_live_session_ids.push(selected);
        }
        let mut interrupted_turn_checkpoints = Vec::new();
        for session in &mut state.sessions {
            session.migrate_legacy_state();
            // A provider runtime belongs to the daemon and may still be
            // streaming after this desktop process restarted. Leave its
            // persisted projection intact until the background attachment
            // check proves there is no live runtime to resume.
            if session.status.is_busy() {
                continue;
            }
            if session.status != SessionStatus::Idle {
                session.status = SessionStatus::Idle;
            }
            let interrupted_turn = if let Some(turn) = session
                .turns
                .last_mut()
                .filter(|turn| turn.status == TurnStatus::Running)
            {
                turn.status = TurnStatus::Interrupted;
                turn.completed_at = Some(unix_time());
                Some(turn.turn_count)
            } else {
                None
            };
            // A crash mid-turn leaves work in the tree worth checkpointing, but
            // one `capture_turn` per interrupted session is upwards of ten
            // `git` invocations each — paid here, before the window has drawn
            // once. Queue them and let the first frames go out first.
            if let Some(turn_count) = interrupted_turn
                && let Some(project_path) = session
                    .workspace
                    .path()
                    .map(std::path::Path::to_path_buf)
                    .or_else(|| project_paths.get(&session.project_id).cloned())
            {
                interrupted_turn_checkpoints.push(PendingCheckpointCapture {
                    session_id: session.id,
                    turn_count,
                    project_path,
                });
            }
            for message in &mut session.messages {
                message.streaming = false;
            }
            for block in &mut session.transcript_blocks {
                block.activities.retain(|activity| {
                    activity
                        .reasoning
                        .as_ref()
                        .is_none_or(|reasoning| !reasoning.content.trim().is_empty())
                });
                for activity in &mut block.activities {
                    activity.complete = true;
                }
            }
            session
                .transcript_blocks
                .retain(|block| !block.activities.is_empty());
        }
        let initial_composer_draft = state
            .selected_session
            .and_then(|selected| state.sessions.iter().find(|session| session.id == selected))
            .and_then(|session| composer_drafts.get_for(session))
            .cloned()
            .unwrap_or_default();
        let crate::persistence::ComposerDraft {
            text: initial_composer_text,
            attachments: initial_composer_attachments,
        } = initial_composer_draft;
        if !initial_composer_text.is_empty() {
            composer.update(cx, |input, cx| input.set_content(initial_composer_text, cx));
        }
        let composer_attachments = initial_composer_attachments
            .into_iter()
            .map(ComposerAttachment::from)
            .collect();
        let probes = ProviderKind::ALL
            .into_iter()
            .map(|provider| ProviderProbe {
                provider,
                installed: false,
                path: None,
                models: Vec::new(),
                agent_presets: Vec::new(),
            })
            .collect::<Vec<_>>();
        let (provider_probe_tx, provider_probe_events) = unbounded();
        let (provider_version_tx, provider_version_events) = unbounded();
        let (provider_detection_tx, provider_detection_events) = unbounded();
        let (computer_permission_tx, computer_permission_events) = unbounded();
        let (event_wake_tx, event_wake_events) = smol::channel::bounded(1);
        let (task_state_sync_tx, task_state_sync_events) = unbounded();
        let (schedule_event_tx, schedule_events) = unbounded();
        #[cfg(target_os = "macos")]
        if crate::computer_use::is_available() {
            let computer_permission_tx = computer_permission_tx.clone();
            let event_wake = event_wake_tx.clone();
            let daemon = daemon.client();
            std::thread::Builder::new()
                .name("waku-computer-permission-probe".into())
                .spawn(move || {
                    let result = match daemon.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::ProbeComputerPermissions { prompt: false },
                    ) {
                        Ok(waku_client::ResponsePayload::ComputerPermissions { permissions }) => {
                            Ok(permissions)
                        }
                        Ok(_) => Err("the daemon returned an invalid permission response".into()),
                        Err(error) => Err(error.to_string()),
                    };
                    if computer_permission_tx.send(result).is_ok() {
                        signal_event_pump(&event_wake);
                    }
                })
                .ok();
        }
        let mut session_navigation = SessionNavigation::default();
        if let Some(session_id) = state.selected_session.filter(|session_id| {
            state
                .sessions
                .iter()
                .any(|session| session.id == *session_id && !session.has_started())
        }) {
            session_navigation.remember_new_task(session_id);
        }
        // Measure visible rows only, with a generous overdraw — the same shape
        // Zed's own agent chat uses. `measure_all` lays out every row in the
        // session on the first frame and again after any structural splice,
        // which a long transcript cannot afford.
        let transcript_rows = ListState::new(0, ListAlignment::Bottom, px(2048.0));
        let anchored_transcript_rows = ListState::new(0, ListAlignment::Top, px(2048.0));
        let branch_picker_list_state = ListState::new(0, ListAlignment::Top, px(152.0));
        let transcript_is_scrolled = Rc::new(Cell::new(false));
        let transcript_anchor_following = Rc::new(Cell::new(false));
        let transcript_tail_recheck = Rc::new(Cell::new(false));
        // A wheel scroll drops tail following and asks the next measured frame
        // whether it landed back on the tail. GPUI re-engages its own tail pin
        // when a bottom-aligned list reaches the end — it represents that end as
        // no logical offset — but a turn renders through the top-aligned
        // anchored list, whose end is an ordinary offset, so only this can.
        transcript_rows.set_scroll_handler({
            let transcript_is_scrolled = transcript_is_scrolled.clone();
            let transcript_anchor_following = transcript_anchor_following.clone();
            let transcript_tail_recheck = transcript_tail_recheck.clone();
            move |event, window, _| {
                transcript_is_scrolled.set(event.is_scrolled);
                transcript_anchor_following.set(false);
                transcript_tail_recheck.set(true);
                window.refresh();
            }
        });
        anchored_transcript_rows.set_scroll_handler({
            let transcript_is_scrolled = transcript_is_scrolled.clone();
            let transcript_anchor_following = transcript_anchor_following.clone();
            let transcript_tail_recheck = transcript_tail_recheck.clone();
            move |event, window, _| {
                transcript_is_scrolled.set(event.is_scrolled);
                transcript_anchor_following.set(false);
                transcript_tail_recheck.set(true);
                window.refresh();
            }
        });
        // Enable GPUI's experimental overlay plane so deferred draws (menus,
        // tooltips, popovers) composite above native content — without it the
        // browser surface would cover them.
        //
        // Both backends of the pinned fork implement it, and both browser
        // hosts render somewhere it can reach: a sibling NSView below GPUI's
        // overlay layer on macOS, a DirectComposition visual between GPUI's
        // base and overlay planes on Windows. When it is unavailable the
        // surface falls back to freezing the page to a bitmap while an
        // overlay is open.
        let scene_overlay_enabled = window.enable_scene_overlay().is_ok();
        let (updater_status, updater_events) = cx
            .try_global::<crate::updater::UpdaterState>()
            .and_then(|state| state.0.as_ref())
            .map(|updater| (updater.status(), Some(updater.events())))
            .unwrap_or_default();
        let entity = cx.new(|cx| {
            let settings_focus = cx.focus_handle();
            let onboarding_add_project_focus = cx.focus_handle();
            let onboarding_projectless_focus = cx.focus_handle();
            let updater_button_focus = cx.focus_handle();
            let model_picker_empty_focus = cx.focus_handle();
            let task_switcher_focus = cx.focus_handle();
            cx.on_focus_out(
                &task_switcher_focus,
                window,
                |this: &mut Self, _, window, cx| {
                    this.cancel_task_switcher(window, cx);
                },
            )
            .detach();
            let mut task_switcher = task_switcher::TaskSwitcherUi::new(task_switcher_focus);
            if let Some(selected_session) = state.selected_session {
                task_switcher.record_access(selected_session);
            }

            cx.on_focus(&updater_button_focus, window, |this: &mut Self, _, cx| {
                this.set_updater_button_focused(true, cx);
            })
            .detach();
            cx.on_blur(&updater_button_focus, window, |this: &mut Self, _, cx| {
                this.set_updater_button_focused(false, cx);
            })
            .detach();

            if let Some(updater_events) = updater_events {
                cx.spawn(async move |this: WeakEntity<Self>, cx| {
                    while let Ok(event) = updater_events.recv().await {
                        if this
                            .update(cx, |this: &mut Self, cx| {
                                this.handle_updater_event(event, cx)
                            })
                            .is_err()
                        {
                            break;
                        }
                    }
                })
                .detach();
            }

            cx.observe_window_appearance(window, |this: &mut Self, window, cx| {
                if this.state.theme == ThemePreference::System {
                    crate::theme::apply_theme_preference(this.state.theme, window, cx);
                    cx.notify();
                }
            })
            .detach();

            cx.observe_window_bounds(window, |this: &mut Self, window, cx| {
                this.capture_window_state(window, cx);
            })
            .detach();

            cx.observe_window_activation(window, |this: &mut Self, window, cx| {
                if window.is_window_active() {
                    this.refresh_bot(cx);
                    this.reload_clean_right_panel_file_editors(cx);
                    // The working tree and branch may have moved while another
                    // app had focus — a checkout in a terminal, an edit in an
                    // editor. Coming back is the moment to re-check.
                    this.invalidate_workspace_queries(cx);
                    if this.settings_page == Some(SettingsPage::ComputerUse) {
                        this.request_computer_permissions(false, cx);
                    }
                    // Skill files are routinely edited in another app; coming
                    // back to the window is the moment to re-read them.
                    if this.settings_page == Some(SettingsPage::Skills) {
                        this.ensure_skills_catalog(true, cx);
                    }
                } else if this.credential_editor.take().is_some() {
                    cx.notify();
                }
            })
            .detach();

            // A closed surface can take the window's focus down with it —
            // closing a browser tab drops the focused address input — and
            // with nothing focused, action availability walks only the root
            // dispatch node, so every app menu item greys out. When focus
            // dies with its element, send it home to the composer, the way
            // Zed's workspace refocuses itself.
            cx.on_focus_lost(window, |this: &mut Self, window, cx| {
                let focus = this.page_focus(cx);
                window.focus(&focus, cx);
            })
            .detach();

            // Edits, not raw notifies: a field also notifies for caret blinks
            // and selection changes, and none of the app chrome depends on
            // those — re-rendering the window twice a second for a blinking
            // caret is exactly what the Performance guidance forbids.
            cx.subscribe(
                &composer,
                |this: &mut Self, _, event: &ComposerEvent, cx| match event {
                    ComposerEvent::Submit(prompt) => {
                        if this.selected_session().is_some_and(|session| {
                            this.response_fork_preparations.contains_key(&session.id)
                                || this.pending_deerflow_approvals.contains_key(&session.id)
                        }) {
                            return;
                        }
                        if let Some(submission) =
                            this.submission_with_attachments(prompt, cx)
                        {
                            this.composer.update(cx, |input, cx| input.clear(cx));
                            this.submit_composer_submission(submission, cx);
                        }
                    }
                    ComposerEvent::SubmitSteer(prompt) => {
                        if this.selected_session().is_none_or(|session| {
                            this.response_fork_preparations.contains_key(&session.id)
                                || this.pending_deerflow_approvals.contains_key(&session.id)
                                || (session.provider == ProviderKind::DeerFlow
                                    && !this.session_can_steer(session))
                        }) {
                            return;
                        }
                        if let Some(submission) = this.submission_with_attachments(prompt, cx) {
                            this.composer.update(cx, |input, cx| input.clear(cx));
                            this.steer_composer_submission(submission, cx);
                        }
                    }
                    ComposerEvent::SteerQueued => {
                        // Staged attachments make this a real draft even when
                        // the text field is empty. Preserve the shortcut's
                        // previous no-op behavior until that draft is sent or
                        // cleared.
                        if this.composer_attachments.is_empty() && !this.bot_blocks_input() {
                            this.steer_oldest_queued_message(cx);
                        }
                    }
                    ComposerEvent::Edited => {
                        this.schedule_composer_draft_save(cx);
                        cx.notify();
                    }
                    ComposerEvent::Focus => {}
                    ComposerEvent::BackspaceOnEmpty => {
                        if this.composer_attachments.pop().is_some() {
                            this.schedule_composer_draft_save(cx);
                            cx.notify();
                        }
                    }
                },
            )
            .detach();

            cx.subscribe(
                &user_input_answer,
                |this: &mut Self, input, event: &InputEvent, cx| match event {
                    InputEvent::Submit(answer) => {
                        this.submit_user_input_custom_answer(answer.clone(), cx);
                    }
                    InputEvent::Edited => {
                        let answer = input.read(cx).content().to_owned();
                        this.update_user_input_custom_answer(answer, cx);
                    }
                    InputEvent::Focus | InputEvent::BackspaceOnEmpty => {}
                },
            )
            .detach();

            // Clipboard images and Finder file copies are attachment payloads,
            // not text paths. The input owns representation priority; Waku
            // owns durable staging and composer/session state.
            cx.subscribe(
                &composer,
                |this: &mut Self, _, event: &ComposerAttachmentPaste, cx| {
                    this.stage_pasted_attachments(event.0.clone(), cx);
                },
            )
            .detach();

            // A normal Cmd-Q waits briefly for this future, so even an edit
            // made inside the debounce window is durable before the process
            // exits. Filesystem work still stays off the UI thread.
            cx.on_app_quit(|this, cx| {
                this.capture_current_composer_draft(cx);
                this.composer_draft_save_generation =
                    this.composer_draft_save_generation.saturating_add(1);
                let generation = this.composer_draft_save_generation;
                let store = this.composer_draft_store.clone();
                let drafts = this.composer_drafts.clone();
                let save = cx
                    .background_executor()
                    .spawn(async move { store.save(drafts, generation) });
                async move {
                    let _ = save.await;
                }
            })
            .detach();

            // Window-frame changes are only mirrored in memory; the quit save
            // is what lands the final position and size on disk.
            cx.on_app_quit(|this, cx| {
                this.team_workbench.supervisor.stop();
                this.save();
                let copies = std::mem::take(&mut this.browser_html_copies);
                cx.background_executor().spawn(async move { drop(copies) })
            })
            .detach();

            // A changed query re-filters the picker rows and renumbers them,
            // so the drawn selection cannot carry over. While a filter is
            // active the cursor lands on the first match so `enter` has a
            // visible target; clearing the query returns to the opening
            // state — nothing highlighted, the current model's row in view.
            cx.subscribe(
                &model_search,
                |this: &mut Self, search, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        if search.read(cx).content().trim().is_empty() {
                            this.model_picker_highlight = None;
                            this.reveal_selected_picker_model();
                        } else {
                            this.model_picker_highlight = Some(0);
                            this.model_picker_scroll.scroll_to_item(0);
                        }
                        cx.notify();
                    }
                },
            )
            .detach();
            cx.subscribe(
                &command_palette_search,
                |this: &mut Self, search, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        let query = search.read(cx).content().to_owned();
                        this.command_palette_query_edited(&query, cx);
                    }
                },
            )
            .detach();
            cx.subscribe(
                &branch_search,
                |this: &mut Self, search, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited)
                        && this.branch_picker_mode == BranchPickerMode::Browse
                    {
                        if search.read(cx).content().trim().is_empty() {
                            this.branch_picker_highlight = None;
                        } else {
                            this.branch_picker_highlight = Some(0);
                            this.branch_picker_list_state.scroll_to_reveal_item(0);
                        }
                        cx.notify();
                    }
                },
            )
            .detach();
            cx.subscribe(
                &branch_create_input,
                |_: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        cx.notify();
                    }
                },
            )
            .detach();
            cx.subscribe(
                &settings_search,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.deerflow_settings.search_key = None;
                        cx.notify();
                    }
                },
            )
            .detach();
            for input in [&daemon_port_input, &daemon_origins_input] {
                cx.subscribe(
                    input,
                    |this: &mut Self, _, event: &InputEvent, cx| match event {
                        InputEvent::Submit(_) => this.apply_daemon_exposure_fields(cx),
                        InputEvent::Edited => cx.notify(),
                        _ => {}
                    },
                )
                .detach();
            }
            for input in [
                &server_connection.address_input,
                &server_connection.token_input,
            ] {
                cx.subscribe(input, |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.server_connection.result = None;
                        cx.notify();
                    }
                })
                .detach();
            }
            cx.subscribe(&skills_search, |this: &mut Self, _, event: &InputEvent, cx| {
                match event {
                    InputEvent::Edited => cx.notify(),
                    InputEvent::Submit(_) if this.settings_page == Some(SettingsPage::DeerFlowSkillCenter) => {
                        this.submit_skill_search(cx);
                    }
                    _ => {}
                }
            })
            .detach();
            cx.subscribe(
                &session_rename_input,
                |this: &mut Self, _, event: &InputEvent, cx| match event {
                    InputEvent::Submit(_) => this.commit_session_rename(cx),
                    InputEvent::Edited if this.session_rename.is_some() => cx.notify(),
                    _ => {}
                },
            )
            .detach();
            cx.subscribe(
                &right_panel_diff_filter,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.sync_right_panel_diff_tree_rows(cx);
                        cx.notify();
                    }
                },
            )
            .detach();
            cx.subscribe(
                &provider_path_input,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Submit(_)) {
                        this.apply_provider_path_override(cx);
                    }
                },
            )
            .detach();

            cx.subscribe(
                &deerflow_settings.model_metadata_search,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.deerflow_model_metadata_search(cx);
                    }
                },
            )
            .detach();
            deerflow_settings.observe_mcp_filter(cx);
            channel_settings.observe_inputs(cx);
            team_workbench.observe_node_editor(cx);
            for (index, input) in deerflow_settings.inputs.iter().enumerate() {
                cx.subscribe(input, move |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.deerflow_field_edited(index, cx);
                    }
                })
                .detach();
            }
            cx.subscribe(&deerflow_settings.provider_model_filter, |this: &mut Self, _, event: &InputEvent, cx| {
                if matches!(event, InputEvent::Edited) {
                    this.deerflow_provider_filter_changed(cx);
                }
            }).detach();
            for input in [&schedule_page.value, &schedule_page.timezone] {
                cx.subscribe(input, |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.schedule_input_edited(cx);
                    }
                })
                .detach();
            }
            cx.subscribe(
                &team_workbench.composer_input,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    match event {
                        InputEvent::Edited => this.team_composer_edited(cx),
                        InputEvent::Submit(_) => this.team_submit_composer(cx),
                        _ => {}
                    }
                },
            )
            .detach();
            cx.subscribe(
                &team_workbench.work.reply_input,
                |this: &mut Self, _, event: &InputEvent, cx| match event {
                    InputEvent::Edited => cx.notify(),
                    InputEvent::Submit(_) => this.team_submit_reply(cx),
                    _ => {}
                },
            )
            .detach();
            // Enter in the create-team / add-member dialogs submits them, and
            // editing a field clears the dialog's stale error.
            for input in [
                &team_workbench.modal_team_name,
                &team_workbench.modal_team_goal,
            ] {
                cx.subscribe(
                    input,
                    |this: &mut Self, _, event: &InputEvent, cx| match event {
                        InputEvent::Submit(_) if this.team_workbench.team_editor.is_some() => {
                            this.team_save_editor(cx)
                        }
                        InputEvent::Edited => this.team_modal_field_edited(cx),
                        _ => {}
                    },
                )
                .detach();
            }
            for input in [
                &team_workbench.modal_member_name,
                &team_workbench.modal_member_desc,
            ] {
                cx.subscribe(
                    input,
                    |this: &mut Self, _, event: &InputEvent, cx| match event {
                        InputEvent::Submit(_)
                            if this.team_workbench.add_member_team_id.is_some() =>
                        {
                            this.team_add_member(cx)
                        }
                        InputEvent::Edited => this.team_modal_field_edited(cx),
                        _ => {}
                    },
                )
                .detach();
            }
            cx.subscribe(
                &team_workbench.work.title,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Submit(_)) {
                        this.confirm_thread_dialog(cx);
                    }
                },
            )
            .detach();
            for (index, input) in deerflow_settings.generation_inputs.iter().enumerate() {
                cx.subscribe(input, move |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.deerflow_generation_edited(index, cx);
                    }
                })
                .detach();
            }
            cx.subscribe(
                &deerflow_settings.feedback_input,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.deerflow_feedback_edited(cx);
                    }
                },
            )
            .detach();
            cx.subscribe(
                &deerflow_settings.missing_input,
                |this: &mut Self, _, event: &InputEvent, cx| {
                    if matches!(event, InputEvent::Edited) {
                        this.deerflow_missing_edited(cx);
                    }
                },
            )
            .detach();

            // Like T3 Code's adapter subscriptions feeding its ingestion
            // worker, provider threads push an edge into this bounded wake
            // channel. The UI does no standing scan: the short follow-up tick
            // exists only to remeasure Markdown after a changed text frame.
            cx.spawn(async move |this, cx| {
                while event_wake_events.recv().await.is_ok() {
                    loop {
                        // The typed queues are drained below, so all wake edges
                        // already represented by those payloads can coalesce.
                        while event_wake_events.try_recv().is_ok() {}
                        let schedule = match this.update(cx, |this, cx| this.drain_event_pump(cx)) {
                            Ok(schedule) => schedule,
                            Err(_) => return,
                        };
                        match schedule {
                            EventPumpSchedule::Idle => break,
                            EventPumpSchedule::StreamFrame => {
                                // Deliberately not raced against the wake
                                // channel: waking per chunk made the notify
                                // rate equal the provider's chunk rate, and
                                // every notify is a full re-render. Chunks
                                // queue during the sleep and fold into the
                                // next drain's single batch.
                                cx.background_executor().timer(STREAM_FRAME_INTERVAL).await;
                            }
                            EventPumpSchedule::BackgroundOutput(delay) => {
                                // A log cache has its own 100 ms batching
                                // cadence. A new provider edge interrupts that
                                // wait; it must not wait behind log rendering.
                                futures_lite::future::race(
                                    async {
                                        let _ = event_wake_events.recv().await;
                                    },
                                    async {
                                        cx.background_executor().timer(delay).await;
                                    },
                                )
                                .await;
                            }
                        }
                    }
                }
            })
            .detach();

            // Maintenance clocks are intentionally independent of provider
            // ingestion and run at the slowest cadence their UI requires.
            cx.spawn(async move |this, cx| {
                loop {
                    cx.background_executor()
                        .timer(BACKGROUND_WORK_TICK_INTERVAL)
                        .await;
                    if this
                        .update(cx, |this, cx| {
                            this.update_local_recovery_notice(cx);
                            this.expire_deerflow_requests(cx);
                            this.maybe_refresh_background_work(cx);
                        })
                        .is_err()
                    {
                        break;
                    }
                }
            })
            .detach();


            cx.spawn(async move |this, cx| {
                loop {
                    cx.background_executor()
                        .timer(IDLE_SESSION_SWEEP_INTERVAL)
                        .await;
                    if this
                        .update(cx, |this, _| this.reap_idle_sessions())
                        .is_err()
                    {
                        break;
                    }
                }
            })
            .detach();

            cx.spawn(async move |this, cx| {
                cx.background_executor()
                    .timer(Duration::from_millis(800))
                    .await;
                loop {
                    if this
                        .update(cx, |this, cx| {
                            this.poll_desktop_schedule_notifications(cx);
                        })
                        .is_err()
                    {
                        break;
                    }
                    cx.background_executor()
                        .timer(SCHEDULE_NOTIFICATION_POLL_INTERVAL)
                        .await;
                }
            })
            .detach();

            let markdown_link_handler: md::render::LinkHandler = {
                let waku = cx.entity().downgrade();
                Rc::new(move |target, _, cx| {
                    let handled = waku
                        .update(cx, |waku, cx| waku.open_transcript_link(target, cx))
                        .unwrap_or(false);
                    if !handled {
                        cx.open_url(target);
                    }
                })
            };

            Self {
                daemon,
                daemon_hostname,
                session_hydrations: HashSet::new(),
                pending_session_activation: None,
                state,
                store,
                home_directory,
                composer,
                user_input_answer,
                composer_drafts,
                composer_draft_store,
                composer_draft_save_generation: 0,
                command_palette: command_palette::CommandPaletteUi::new(command_palette_search),
                task_switcher,
                credential_editor: None,
                credential_submissions: HashMap::new(),
                model_search,
                branch_search,
                branch_create_input,
                settings_search,
                daemon_port_input,
                daemon_origins_input,
                daemon_reconfigure_pending: false,
                daemon_token_revealed: false,
                server_connection,
                settings_focus,
                onboarding_add_project_focus,
                onboarding_projectless_focus,
                automatic_updates_enabled: cx
                    .try_global::<crate::updater::UpdaterState>()
                    .and_then(|updater| updater.0.as_ref())
                    .is_some_and(|updater| updater.automatically_checks_for_updates()),
                updater_status,
                updater_button_focus,
                updater_button_hovered: false,
                updater_button_focused: false,
                updater_button_width: Rc::new(Cell::new(UPDATER_BUTTON_COLLAPSED_WIDTH)),
                updater_button_label_reveal: Rc::new(Cell::new(0.0)),
                updater_button_animation_from_width: UPDATER_BUTTON_COLLAPSED_WIDTH,
                updater_button_animation_from_reveal: 0.0,
                updater_button_animation_generation: 0,
                probes,
                provider_probe_tx,
                provider_probe_events,
                provider_model_discoveries: HashSet::new(),
                provider_model_discoveries_pending: HashSet::new(),
                provider_versions: HashMap::new(),
                provider_version_tx,
                provider_version_events,
                provider_version_probes_pending: HashSet::new(),
                provider_detection_tx,
                provider_detection_events,
                provider_detection_remaining: 0,
                provider_detection_checked_at: None,
                expanded_provider_settings: None,
                provider_path_input,
                deerflow_settings,
                search_plugins,
                channel_settings,
                schedule_page,
                schedule_inbox: schedules::ScheduleNotificationInbox::default(),
                bot: bot::Bot::default(),
                workspace_page: WorkspacePage::Chat,
                team_workbench,
                deerflow_approval_states: HashMap::new(),
                pending_deerflow_approvals: HashMap::new(),
                computer_permissions: ComputerPermissions::default(),
                computer_permission_tx,
                computer_permission_events,
                computer_permission_request_pending: false,
                computer_use_app_icons: RefCell::new(HashMap::new()),
                computer_use_app_icon_loads: RefCell::new(HashSet::new()),
                open_in_apps: Rc::new(Vec::new()),
                model_picker_tab: None,
                model_picker_highlight: None,
                model_picker_scroll: ScrollHandle::new(),
                model_picker_tab_scroll: ScrollHandle::new(),
                model_picker_scrollbar: ScrollbarState::new(),
                model_picker_empty_focus,
                branch_picker_mode: BranchPickerMode::Browse,
                branch_picker_highlight: None,
                branch_picker_list_state,
                branch_picker_row_cache: RefCell::new(Vec::new()),
                branch_snapshots: QueryCache::new(MAX_CACHED_WORKSPACES),
                visible_branch_snapshot: None,
                branch_operation_pending: false,
                commit_dialog: None,
                idle_runtime_starts: HashSet::new(),
                commit_operation: None,
                // Providers × workspaces; both scans are small, the cache
                // only exists to keep them off the frame path.
                slash_commands: QueryCache::new(2 * MAX_CACHED_WORKSPACES),
                slash_command_index: Rc::new(Vec::new()),
                slash_command_index_key: None,
                slash_command_index_loading: false,
                mention_files: QueryCache::new(MAX_CACHED_WORKSPACES),
                mention_file_index: Rc::new(Vec::new()),
                mention_file_index_path: None,
                mention_file_index_loading: false,
                composer_sources_stale: false,
                composer_autocomplete: autocomplete::AutocompleteUi::new(),
                composer_attachments,
                image_preview: None,
                image_preview_generation: 0,
                mermaid_preview: None,
                remote_images: RefCell::new(HashMap::new()),
                event_wake_tx,
                task_state_sync_tx,
                task_state_sync_events,
                schedule_event_tx,
                schedule_events,
                local_recovery_notice_visible: false,
                local_action_notice: None,
                retry_local_draft_save: false,
                retry_local_state_save: false,
                queues_waiting_for_connection: HashSet::new(),
                runtimes: HashMap::new(),
                runtime_attach_pending: HashSet::new(),
                runtime_attach_misses: HashMap::new(),
                background_work: HashMap::new(),
                deerflow_tasks: HashMap::new(),
                last_background_work_tick: Instant::now(),
                submission_preparations: HashSet::new(),
                escape_stop_confirmation: EscapeStopConfirmation::default(),
                response_fork_preparations: HashMap::new(),
                pending_queue_drains: Vec::new(),
                stream_state_dirty: false,
                last_stream_save: Instant::now(),
                activities_expanded: HashMap::new(),
                expanded_activity_items: HashMap::new(),
                expanded_turns: HashSet::new(),
                expanded_changed_files: HashSet::new(),
                transcript_control_focuses: RefCell::new(HashMap::new()),
                session_navigation,
                session_rename: None,
                session_rename_input,
                sidebar_collapsed_groups: HashSet::new(),
                sidebar_project_reveal_counts: HashMap::new(),
                sidebar_group_header_focuses: RefCell::new(HashMap::new()),
                sidebar_group_compose_focuses: RefCell::new(HashMap::new()),
                sidebar_show_more_focuses: RefCell::new(HashMap::new()),
                sidebar_visible,
                sidebar_width,
                right_panel_visible,
                right_panel_width,
                sidebar_slide: None,
                right_panel_slide: None,
                sidebar_rendered_width: if sidebar_visible { sidebar_width } else { 0.0 },
                right_panel_rendered_width: if right_panel_visible {
                    right_panel_width
                } else {
                    0.0
                },
                fps_counter_visible: false,
                panel_resize_drag: None,
                computer_use_preview_position: None,
                right_panel_session_states: HashMap::new(),
                right_panel_surfaces: Vec::new(),
                right_panel_active_surface: None,
                right_panel_tabs_scroll_handle: ScrollHandle::new(),
                right_panel_files_scroll_handle: ScrollHandle::new(),
                right_panel_files_scrollbar: ScrollbarState::new(),
                right_panel_diff_filter,
                right_panel_diff_list_state: ListState::new(0, ListAlignment::Top, px(512.0)),
                right_panel_diff_scrollbar: ScrollbarState::new(),
                right_panel_diff_selection: TranscriptSelection::default(),
                right_panel_diff_tree_list_state: ListState::new(0, ListAlignment::Top, px(180.0))
                    .with_uniform_item_height(px(30.0)),
                right_panel_diff_tree_scrollbar: ScrollbarState::new(),
                right_panel_editor_scroll_handle: ScrollHandle::new(),
                right_panel_editor_scrollbar: ScrollbarState::new(),
                file_preview_markdown: RefCell::new(None),
                file_preview_selection: TranscriptSelection::default(),
                file_preview_list_state: ListState::new(0, ListAlignment::Top, px(512.0)),
                file_preview_scrollbar: ScrollbarState::new(),
                right_panel_pending_tab_reveal: None,
                right_panel_pending_terminal_focus: None,
                right_panel_expanded_paths: HashSet::new(),
                right_panel_files_selected_path: None,
                right_panel_file_tree_width: DEFAULT_FILE_TREE_WIDTH,
                right_panel_file_editors: HashMap::new(),
                right_panel_image_revision: 0,
                file_search: None,
                right_panel_diff_source: ReviewDiffSource::default(),
                right_panel_diff_snapshot: None,
                right_panel_diff_loading: false,
                right_panel_diff_error: None,
                right_panel_diff_generation: 0,
                right_panel_diff_selected_file: None,
                right_panel_diff_expanded_paths: HashSet::new(),
                right_panel_diff_tree_rows: RefCell::new(Vec::new()),
                right_panel_diff_tree_cursor: None,
                right_panel_working_tree: Vec::new(),
                published_request: None,
                pending_tree_reveal: None,
                working_trees: QueryCache::new(MAX_CACHED_WORKSPACES),
                workspace_queries_stale: false,
                right_panel_terminals: HashMap::new(),
                right_panel_browsers: HashMap::new(),
                browser_html_copies: Vec::new(),
                right_panel_pending_browser_focus: None,
                scene_overlay_enabled,
                settings_page: crate::daemon::startup_connection()
                    .error
                    .is_some()
                    .then_some(SettingsPage::Daemon),
                skills_catalog: None,
                skills_scan_generation: 0,
                skills_scan_pending: false,
                skills_scanned_at: None,
                skills_search,
                skills_list_state: ListState::new(0, ListAlignment::Top, px(512.0)),
                skills_scrollbar: ScrollbarState::new(),
                skills_rows: RefCell::new(Vec::new()),
                skills_selected: None,
                skills_detail_markdown: RefCell::new(None),
                skills_selection: TranscriptSelection::default(),
                skills_detail_scroll: ScrollHandle::new(),
                skills_detail_scrollbar: ScrollbarState::new(),
                skills_source_filter: None,
                skills_delete_arming: None,
                settings_scroll: ScrollHandle::new(),
                settings_scrollbar: ScrollbarState::new(),
                header_drag_armed: false,
                toast: startup_toast.map(|message| ToastState {
                    message,
                    tone: ToastTone::Alert,
                    id: 0,
                    timer_generation: 0,
                    duration_remaining: DEFAULT_TOAST_DURATION,
                    timer_started: None,
                    hovered: false,
                }),
                toast_generation: 0,
                copied_control_feedback: HashMap::new(),
                copied_control_generation: 0,
                copied_message_feedback: HashMap::new(),
                copied_message_generation: 0,
                copied_activity_feedback: HashMap::new(),
                copied_activity_generation: 0,
                message_edit: None,
                transcript_rows,
                anchored_transcript_rows,
                sidebar_lists: sidebar::SidebarLists::default(),
                sidebar_branch_labels: RefCell::new(HashMap::new()),
                sidebar_branch_scan_fingerprint: Cell::new(None),
                sidebar_branch_scan_generation: Cell::new(0),
                transcript_row_kinds: RefCell::new(Vec::new()),
                transcript_row_kinds_fingerprint: Cell::new(None),
                transcript_navigation_turns: RefCell::new(Rc::new(Vec::new())),
                transcript_navigation_turns_fingerprint: Cell::new(None),
                assistant_footer_cache: RefCell::new(HashMap::new()),
                assistant_footer_fingerprint: Cell::new(None),
                hovered_response_row: None,
                checkpoint_ref_cache: RefCell::new(HashMap::new()),
                checkpoint_ref_generation: Cell::new(0),
                checkpoint_ref_prefetch: Cell::new(None),
                pending_checkpoint_captures: interrupted_turn_checkpoints,
                checkpoint_captures_in_flight: HashSet::new(),
                last_idle_session_sweep: Instant::now(),
                transcript_anchor: Cell::new(None),
                transcript_anchor_end_space: Rc::new(Cell::new(Pixels::ZERO)),
                transcript_anchor_following,
                transcript_tail_recheck,
                transcript_is_scrolled,
                transcript_scroll_to_bottom_visible: Cell::new(false),
                transcript_scrollbar_dragging: Cell::new(false),
                transcript_layout_width: Cell::new(Pixels::ZERO),
                message_markdown: RefCell::new(HashMap::new()),
                user_message_viewports: RefCell::new(HashMap::new()),
                activity_markdown: RefCell::new(HashMap::new()),
                reasoning_window_starts: RefCell::new(HashMap::new()),
                activity_scroll_viewports: RefCell::new(HashMap::new()),
                activity_diffs: RefCell::new(HashMap::new()),
                activity_diff_viewports: RefCell::new(HashMap::new()),
                markdown_link_handler,
                transcript_selection: TranscriptSelection::default(),
                transcript_focus: cx.focus_handle(),
                transcript_search: None,
                toast_selection: TranscriptSelection::default(),
                transcript_scrollbar: ScrollbarState::new(),
                menus: RefCell::new(HashMap::new()),
                navigation_rail: navigation_rail.clone(),
                navigation_rail_reset_generation: Cell::new(0),
                sidebar_pane: sidebar_pane.clone(),
                transcript_pane: transcript_pane.clone(),
                right_panel_pane: right_panel_pane.clone(),
                time_label_wake: Cell::new(None),
                time_label_wake_generation: Cell::new(0),
                fps_last_frame: Instant::now(),
                fps_frame_count: 0,
                fps_value: 0,
            }
        });
        navigation_rail.update(cx, |rail, _| rail.set_waku(entity.downgrade()));
        for pane in [&sidebar_pane, &transcript_pane, &right_panel_pane] {
            pane.update(cx, |pane, cx| pane.bind(&entity, cx));
        }
        let initial_row_count = entity.read(cx).transcript_row_count();
        entity.read(cx).reset_transcript_rows(initial_row_count);
        entity.update(cx, |this, cx| this.team_index(cx));
        (entity, startup_live_session_ids)
    }
}

#[cfg(test)]
mod tests;
