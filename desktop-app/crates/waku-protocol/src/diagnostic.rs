//! Language-neutral desktop diagnostics. Codes and parameter names are wire
//! identifiers. Keep the original text alongside them for older peers.
use std::{borrow::Cow, collections::HashMap, fmt, sync::LazyLock};

use serde::{Deserialize, Deserializer, Serialize};

// Derive the wire type, lookup and legacy compatibility table together. The
// receiver can only select a known diagnostic, never an arbitrary UI key.
macro_rules! diagnostics {
    ($($name:ident $({ $($arg:ident),+ })? => $key:literal,)+) => {
        #[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
        #[serde(tag = "code", content = "params", rename_all = "snake_case")]
        pub enum Diagnostic {
            $($name $({ $($arg: String),+ })?,)+
        }

        impl Diagnostic {
            pub fn render(&self, locale: &str) -> String {
                // An unconfirmed deletion may carry a second daemon diagnostic.
                // Limit nesting to one level and leave external details untouched.
                if let Self::DeleteUncertain { message } = self
                    && let Some(inner) = Self::from_legacy(message)
                    && !matches!(inner, Self::DeleteUncertain { .. })
                {
                    return rust_i18n::t!(
                        "deerflow.error.delete_uncertain", locale = locale,
                        message = inner.render(locale)
                    ).into_owned();
                }
                match self {
                    $(Self::$name $({ $($arg),+ })? => {
                        rust_i18n::t!($key, locale = locale $(, $($arg = $arg),+)?).into_owned()
                    },)+
                }
            }

            fn catalog() -> &'static LegacyCatalog {
                static CATALOG: LazyLock<LegacyCatalog> = LazyLock::new(|| {
                    let mut catalog = LegacyCatalog::default();
                    for locale in ["zh-CN", "en"] {
                        $(diagnostics!(@register catalog, locale, $name, $key $(, $($arg),+)?);)+
                    }
                    catalog
                });
                &CATALOG
            }

            #[cfg(test)]
            fn examples() -> Vec<Self> {
                vec![$(Self::$name $({ $($arg: stringify!($arg).to_string()),+ })?,)+]
            }
        }
    };
    (@register $catalog:ident, $locale:ident, $name:ident, $key:literal) => {
        $catalog.exact.insert(rust_i18n::t!($key, locale = $locale).into_owned(), Diagnostic::$name);
    };
    (@register $catalog:ident, $locale:ident, $name:ident, $key:literal, $($arg:ident),+) => {
        $catalog.patterns.push((
            rust_i18n::t!($key, locale = $locale).into_owned(),
            |mut values| Some(Diagnostic::$name { $($arg: values.remove(stringify!($arg))?),+ })
        ));
    };
}

diagnostics! {
    AudioAttachment { format } => "deerflow.error.audio_attachment",
    ImageUnavailable => "deerflow.error.image_unavailable",
    DeletePending => "deerflow.error.delete_pending",
    SessionMismatch => "deerflow.error.session_mismatch",
    SessionUnverified => "deerflow.error.session_unverified",
    SessionBusy => "deerflow.error.session_busy",
    SessionUnsaved => "deerflow.error.session_unsaved",
    DeleteTarget => "deerflow.error.delete_target",
    DeleteIncomplete => "deerflow.error.delete_incomplete",
    BindingMissing => "deerflow.error.binding_missing",
    BindingRead => "deerflow.error.binding_read",
    BindingSize => "deerflow.error.binding_size",
    BindingInvalid => "deerflow.error.binding_invalid",
    BindingRelative => "deerflow.error.binding_relative",
    DatabaseMissing { path } => "deerflow.error.database_missing",
    BindingOutside => "deerflow.error.binding_outside",
    DatabaseConflict => "deerflow.error.database_conflict",
    McpSize => "deerflow.error.mcp_size",
    McpRead => "deerflow.error.mcp_read",
    McpJson => "deerflow.error.mcp_json",
    McpFields => "deerflow.error.mcp_fields",
    McpCount => "deerflow.error.mcp_count",
    McpName => "deerflow.error.mcp_name",
    McpCommand { server } => "deerflow.error.mcp_command",
    McpArgs { server } => "deerflow.error.mcp_args",
    McpEnv { server } => "deerflow.error.mcp_env",
    McpUrl { server } => "deerflow.error.mcp_url",
    McpHeaderCount { server } => "deerflow.error.mcp_header_count",
    McpHeaders { server } => "deerflow.error.mcp_headers",
    McpIdentity { server } => "deerflow.error.mcp_identity",
    McpCredentials { server } => "deerflow.error.mcp_credentials",
    McpPath => "deerflow.error.mcp_path",
    McpSave => "deerflow.error.mcp_save",
    ConfigMissing { path } => "deerflow.error.config_missing",
    AcpConfig => "deerflow.error.acp_config",
    McpRevisionMissing => "deerflow.error.mcp_revision_missing",
    McpConflict => "deerflow.error.mcp_conflict",
    McpExecutable { server } => "deerflow.error.mcp_executable",
    McpPartialSave => "deerflow.error.mcp_partial_save",
    BridgeMissing { path } => "deerflow.error.bridge_missing",
    DataDirMissing => "deerflow.error.data_dir_missing",
    DataDirMismatch { actual, expected } => "deerflow.error.data_dir_mismatch",
    DataDirUnknown => "deerflow.error.data_dir_unknown",
    EndpointRead => "deerflow.error.endpoint_read",
    EndpointSize => "deerflow.error.endpoint_size",
    EndpointFormat => "deerflow.error.endpoint_format",
    EndpointLoopback => "deerflow.error.endpoint_loopback",
    EndpointParameters => "deerflow.error.endpoint_parameters",
    RuntimeConfig => "deerflow.error.runtime_config",
    RuntimeDirectory => "deerflow.error.runtime_directory",
    ManageJson => "deerflow.error.manage_json",
    ManageSize => "deerflow.error.manage_size",
    ManageConnect => "deerflow.error.manage_connect",
    ManageHandshake => "deerflow.error.manage_handshake",
    InvalidJson => "deerflow.error.invalid_json",
    McpUnavailable { error } => "deerflow.error.mcp_unavailable",
    Applying => "deerflow.error.applying",
    CancelApply => "deerflow.error.cancel_apply",
    StopTasks => "deerflow.error.stop_tasks",
    ReloadFailed => "deerflow.error.reload_failed",
    UnsupportedOperation { operation } => "deerflow.error.unsupported_operation",
    OperationFailed => "deerflow.error.operation_failed",
    ResponseEmpty => "deerflow.error.response_empty",
    ManageResponse => "deerflow.error.manage_response",
    ManageClosed => "deerflow.error.manage_closed",
    ManageLimit => "deerflow.error.manage_limit",
    ManageEncoding => "deerflow.error.manage_encoding",
    StartFailed => "deerflow.error.start_failed",
    TimedOut => "deerflow.error.timed_out",
    OutputRead => "deerflow.error.output_read",
    StderrRead => "deerflow.error.stderr_read",
    OutputSize => "deerflow.error.output_size",
    OutputEncoding => "deerflow.error.output_encoding",
    ServiceFailed => "deerflow.error.service_failed",
    TransportSkipped { servers } => "deerflow.error.transport_skipped",
    ApprovalPending => "deerflow.failure.approval_pending",
    SessionOptions { error } => "deerflow.error.session_options",
    WorkingDirectory { error } => "deerflow.error.working_directory",
    AudioUnsupported => "deerflow.error.audio_unsupported",
    CleanupPending => "deerflow.failure.cleanup_pending",
    CleanupFailed => "deerflow.failure.cleanup_failed",
    CleanupCompleted => "deerflow.failure.cleanup_completed",
    LeaseFailed => "deerflow.failure.lease_failed",
    LeaseLost => "deerflow.failure.lease_lost",
    SearchStopped => "deerflow.failure.search_stopped",
    SearchInvalid => "deerflow.failure.search_invalid",
    WaitingInput => "deerflow.failure.waiting_input",
    Unfinished => "deerflow.failure.unfinished",
    ResumeStopped => "deerflow.failure.resume_stopped",
    Unresumable => "deerflow.failure.unresumable",
    Stopped => "deerflow.failure.stopped",
    Conflict => "deerflow.failure.conflict",
    ModelResponse => "deerflow.failure.model_response",
    ModelTransport => "deerflow.failure.model_transport",
    ModelCircuitOpen { seconds } => "deerflow.failure.model_circuit_open",
    CheckpointSize => "deerflow.failure.checkpoint_size",
    CheckpointInvalid => "deerflow.failure.checkpoint_invalid",
    CheckpointSave => "deerflow.failure.checkpoint_save",
    RateLimited => "deerflow.failure.rate_limited",
    UnsafeEnd => "deerflow.error.unsafe_end",
    TaskDisconnected => "deerflow.driver.task_disconnected",
    UnknownOutcome => "deerflow.failure.unknown_outcome",
    AutoStopped => "deerflow.failure.auto_stopped",
    TaskConnection => "deerflow.error.task_connection",
    TaskCapability => "deerflow.error.task_capability",
    TaskBudget => "deerflow.error.task_budget",
    ReceiptPage => "deerflow.error.receipt_page",
    TaskPage => "deerflow.error.task_page",
    CancelUnavailable => "deerflow.error.cancel_unavailable",
    CancelScope => "deerflow.error.cancel_scope",
    ApprovalDetails => "deerflow.error.approval_details",
    ApprovalParameters => "deerflow.error.approval_parameters",
    ResumeUnavailable => "deerflow.error.resume_unavailable",
    AuthorizationUnavailable => "deerflow.error.authorization_unavailable",
    RunIdLength => "deerflow.error.run_id_length",
    ArtifactPage => "deerflow.error.artifact_page",
    ArtifactRequest => "deerflow.error.artifact_request",
    RunVersion => "deerflow.error.run_version",
    RequestSize => "deerflow.error.request_size",
    ResumeChannel => "deerflow.error.resume_channel",
    Busy => "deerflow.failure.busy",
    RequestEncoding => "deerflow.error.request_encoding",
    InvalidResponse => "deerflow.failure.invalid_response",
    Retry => "deerflow.failure.retry",
    Timeout => "deerflow.failure.timeout",
    ChatBusy => "deerflow.failure.chat_busy",
    ResumeFailed => "deerflow.failure.resume_failed",
    ResumeConnection => "deerflow.failure.resume_connection",
    ResourcesIncompatible => "deerflow.failure.resources_incompatible",
    ResourcesWaiting => "deerflow.failure.resources_waiting",
    SessionDisconnected => "deerflow.error.session_disconnected",
    DeleteUncertain { message } => "deerflow.error.delete_uncertain",
    TaskServiceUnsupported => "deerflow.tasks.unsupported",
    TaskServiceDisconnected => "deerflow.tasks.disconnected",
    LimitsDisconnected => "deerflow.tasks.limits_disconnected",
    BudgetSaveTimeout => "deerflow.budget.save_timeout",
    BudgetReadTimeout => "deerflow.budget.read_timeout",
    SessionInterrupted => "deerflow.session.interrupted",
    StatusUnconfirmed => "deerflow.driver.status_unconfirmed",
}

type Build = fn(HashMap<&str, String>) -> Option<Diagnostic>;

#[derive(Default)]
struct LegacyCatalog {
    exact: HashMap<String, Diagnostic>,
    patterns: Vec<(String, Build)>,
}

// Match the entire old template, preserving substitutions verbatim. Never
// interpret provider prose containing only part of a known message.
fn capture<'a>(template: &'a str, text: &str) -> Option<HashMap<&'a str, String>> {
    let (prefix, pattern) = template.split_once("%{")?;
    let mut rest = text.strip_prefix(prefix)?;
    let mut values = HashMap::new();
    let mut parts = pattern.split("%{").peekable();
    while let Some(part) = parts.next() {
        let (key, suffix) = part.split_once('}')?;
        let (value, tail) = if parts.peek().is_some() {
            rest.rsplit_once(suffix)?
        } else {
            (rest.strip_suffix(suffix)?, "")
        };
        values.insert(key, value.to_owned());
        rest = tail;
    }
    Some(values)
}

impl Diagnostic {
    /// Used for both an immediate ACP response and a later execution lookup.
    pub fn cleanup_outcome(status: &str) -> Option<Self> {
        match status {
            "failed" => Some(Self::CleanupFailed),
            "completed" => Some(Self::CleanupCompleted),
            "cancelled" => Some(Self::Stopped),
            "needs_reconciliation" => Some(Self::UnsafeEnd),
            "waiting_input" => Some(Self::WaitingInput),
            _ => None,
        }
    }

    pub fn from_legacy(text: &str) -> Option<Self> {
        let catalog = Self::catalog();
        catalog.exact.get(text).cloned().or_else(|| {
            catalog
                .patterns
                .iter()
                .find_map(|(pattern, build)| build(capture(pattern, text)?))
        })
    }

    pub fn localized(&self) -> String {
        self.render(&rust_i18n::locale())
    }

    /// Refresh only application-generated notices kept by settings and task
    /// panels. Do not re-run operations, alter task codes or replace a provider's
    /// free-form error with a guess based on a substring.
    pub fn refresh_cached(text: &mut String) {
        for locale in ["en", "zh-CN"] {
            for key in [
                "deerflow.settings.apply_failed",
                "deerflow.tasks.failure_with_code",
            ] {
                let pattern = rust_i18n::t!(key, locale = locale);
                let Some(args) = capture(&pattern, text) else {
                    continue;
                };
                if let Some(error) = args.get("error") {
                    *text = tr!(
                        "deerflow.settings.apply_failed",
                        error = Self::localize_legacy(error)
                    );
                    return;
                }
                if let (Some(message), Some(code)) = (args.get("message"), args.get("code"))
                    && let Some(diagnostic) = Self::from_legacy(message)
                {
                    *text = tr!(
                        "deerflow.tasks.failure_with_code",
                        message = diagnostic.localized(),
                        code = code
                    );
                    return;
                }
            }
        }
        if let Some(diagnostic) = Self::from_legacy(text) {
            *text = diagnostic.localized();
        }
    }

    pub fn localize_legacy(text: &str) -> Cow<'_, str> {
        match Self::from_legacy(text) {
            Some(diagnostic) => Cow::Owned(diagnostic.localized()),
            None => Cow::Borrowed(text),
        }
    }
}

// Preserve the established fallback for older clients independently of the
// daemon's process locale. New clients render the diagnostic themselves.
impl fmt::Display for Diagnostic {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.render("zh-CN"))
    }
}

impl std::error::Error for Diagnostic {}

/// An unknown future code must not prevent the client reading the fallback.
pub(crate) fn optional<'de, D: Deserializer<'de>>(d: D) -> Result<Option<Diagnostic>, D::Error> {
    let value = serde_json::Value::deserialize(d)?;
    Ok(serde_json::from_value(value).ok())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn diagnostics_round_trip_in_both_languages() {
        for example in Diagnostic::examples() {
            let json = serde_json::to_value(&example).unwrap();
            assert_eq!(serde_json::from_value::<Diagnostic>(json).unwrap(), example);
            for locale in ["en", "zh-CN"] {
                let text = example.render(locale);
                assert!(
                    !text.contains("%{") && !text.starts_with("deerflow."),
                    "{text}"
                );
                assert_eq!(
                    Diagnostic::from_legacy(&text).as_ref(),
                    Some(&example),
                    "{text}"
                );
            }
        }
        let message = format!("provider: {}", Diagnostic::TaskDisconnected);
        assert_eq!(Diagnostic::from_legacy(&message), None);
    }

    #[test]
    fn diagnostic_wire_preserves_legacy_and_future_messages() {
        use crate::{
            RpcError, WireDriverEvent, event_from_wire, event_to_wire, model::DriverEvent,
        };
        use serde_json::json;
        let typed = Diagnostic::McpCommand {
            server: "example".into(),
        };
        let error = RpcError::from(anyhow::anyhow!(typed.clone()));
        let json = serde_json::to_value(error).unwrap();
        assert_eq!(json["message"], typed.to_string());
        assert_eq!(json["diagnostic"]["code"], "mcp_command");
        assert_eq!(json["diagnostic"]["params"]["server"], "example");
        for legacy in [
            json!({"message":"unknown provider error"}),
            json!({"message":"unknown provider error","diagnostic":{"code":"future","params":{"x":"secret"}}}),
        ] {
            let decoded: RpcError = serde_json::from_value(legacy).unwrap();
            assert!(decoded.diagnostic.is_none());
            assert_eq!(decoded.to_string(), "unknown provider error");
        }
        let wire = event_to_wire(DriverEvent::Diagnostic(typed.clone())).unwrap();
        assert_eq!(wire.kind, "error");
        assert_eq!(wire.payload, typed.to_string());
        let mut json = serde_json::to_value(wire).unwrap();
        let decoded: WireDriverEvent = serde_json::from_value(json.clone()).unwrap();
        assert!(
            matches!(event_from_wire(decoded).unwrap(), DriverEvent::Diagnostic(d) if d == typed)
        );
        json.as_object_mut().unwrap().remove("diagnostic");
        let old = serde_json::from_value(json).unwrap();
        assert!(
            matches!(event_from_wire(old).unwrap(), DriverEvent::Error(text) if text == typed.to_string())
        );
    }

    #[test]
    fn nested_delete_error_and_interpolation_are_localized_once() {
        let deletion = Diagnostic::DeleteUncertain {
            message: Diagnostic::DeleteTarget.to_string(),
        };
        assert!(
            deletion
                .render("en")
                .ends_with(&Diagnostic::DeleteTarget.render("en"))
        );
        let diagnostic = Diagnostic::DataDirMismatch {
            actual: "x%{expected}".into(),
            expected: "y".into(),
        };
        assert!(diagnostic.render("en").contains("x%{expected}"));
    }
}
