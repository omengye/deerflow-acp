//! Public model metadata. All entry points below perform blocking work and must
//! run on a background executor, never from a render or row-building callback.
//! Model endpoints and credentials are deliberately not accepted by this API.

use std::fs::{self, File};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, Once, OnceLock};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use base64::Engine as _;
use serde::{Deserialize, Serialize};
use serde_json::Value;

const MAX_BYTES: usize = 20 * 1024 * 1024;
const CACHE_TTL: Duration = Duration::from_secs(12 * 60 * 60);
const FAILURE_COOLDOWN: Duration = Duration::from_secs(10 * 60);

#[derive(Clone, Debug, Default)]
pub(super) struct Catalog {
    pub(super) entries: Vec<CatalogEntry>,
}

impl Catalog {
    /// The parser orders entries by ID so a multi-model import reads only the
    /// relevant rows for each ID, even for a gateway with thousands of models.
    pub(super) fn by_id(&self, id: &str) -> &[CatalogEntry] {
        let start = self
            .entries
            .partition_point(|row| row.model_id.as_str() < id);
        let matches = &self.entries[start..];
        &matches[..matches.partition_point(|row| row.model_id == id)]
    }
}

#[derive(Clone, Debug)]
pub(super) struct CatalogEntry {
    pub(super) provider_id: String,
    pub(super) provider_name: String,
    pub(super) model_id: String,
    pub(super) canonical_id: Option<String>,
    pub(super) name: String,
    pub(super) api: Option<String>,
    pub(super) context_window: Option<u64>,
    pub(super) max_supported_output_tokens: Option<u64>,
    pub(super) supports_vision: Option<bool>,
    pub(super) reasoning_efforts: Vec<String>,
}

#[derive(Clone, Debug)]
pub(super) struct CatalogSnapshot {
    pub(super) catalog: Arc<Catalog>,
    /// Unix seconds at the last successful download or conditional validation.
    pub(super) fetched_at: u64,
    pub(super) stale: bool,
    pub(super) warning: Option<String>,
}

/// Loads the local public catalog without accessing the network. Background only.
pub(super) fn load_cached() -> Option<CatalogSnapshot> {
    service().load_cached()
}

/// Refreshes in the background, retaining the last usable catalog on any error.
/// Explicit refresh skips the 12-hour TTL, but respects the failure cooldown.
pub(super) fn refresh(
    force: bool,
    daemon: &waku_client::DaemonSupervisor,
) -> Result<CatalogSnapshot, String> {
    service().refresh_with(force, |validators| download(daemon, validators))
}

/// Use available local metadata immediately. With no cache, join (or start)
/// the same request used by automatic maintenance.
pub(super) fn catalog_for_use(
    daemon: &waku_client::DaemonSupervisor,
) -> Result<CatalogSnapshot, String> {
    load_cached()
        .map(Ok)
        .unwrap_or_else(|| refresh(false, daemon))
}

/// Time until the next automatic check, based on the persisted last success or
/// this process's last failure. Reads the cache on first use. Background only.
pub(super) fn next_refresh_after() -> Duration {
    service().next_refresh_after()
}

fn service() -> &'static CatalogService {
    static SERVICE: OnceLock<CatalogService> = OnceLock::new();
    SERVICE.get_or_init(|| {
        let path = dirs::cache_dir().map(|directory| {
            directory
                .join(waku_protocol::identity::DATA_DIRECTORY_NAME)
                .join("models-dev")
                .join("catalog-v1.json")
        });
        CatalogService::new(path)
    })
}

#[derive(Default)]
struct State {
    in_flight: bool,
    snapshot: Option<CatalogSnapshot>,
    validators: Validators,
    last_failure: Option<(Instant, String)>,
}

struct CatalogService {
    path: Option<PathBuf>,
    initialized: Once,
    completed: Condvar,
    state: Mutex<State>,
}

impl CatalogService {
    fn new(path: Option<PathBuf>) -> Self {
        Self {
            path,
            initialized: Once::new(),
            completed: Condvar::new(),
            state: Mutex::new(State::default()),
        }
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|error| error.into_inner())
    }

    fn initialize(&self) {
        self.initialized.call_once(|| {
            if let Some((snapshot, validators)) = self.path.as_deref().and_then(read_cache) {
                let mut state = self.lock();
                state.snapshot = Some(snapshot);
                state.validators = validators;
            }
        });
    }

    fn load_cached(&self) -> Option<CatalogSnapshot> {
        self.initialize();
        let state = self.lock();
        let mut snapshot = state.snapshot.clone()?;
        snapshot.stale |= expired(snapshot.fetched_at);
        Some(snapshot)
    }

    fn next_refresh_after(&self) -> Duration {
        self.initialize();
        let state = self.lock();
        if let Some((attempt, _)) = &state.last_failure {
            return FAILURE_COOLDOWN.saturating_sub(attempt.elapsed());
        }
        state.snapshot.as_ref().map_or(Duration::ZERO, |snapshot| {
            until_expiry(snapshot.fetched_at, unix_time())
        })
    }

    fn refresh_with(
        &self,
        force: bool,
        fetch: impl FnOnce(&Validators) -> Result<Download, String>,
    ) -> Result<CatalogSnapshot, String> {
        self.initialize();
        let mut state = self.lock();
        if state.in_flight {
            // A disk-only reader can still use load_cached(). A caller asking
            // for a refresh joins the outstanding request, including its error.
            state = self
                .completed
                .wait_while(state, |s| s.in_flight)
                .unwrap_or_else(|error| error.into_inner());
            if let Some((_, error)) = &state.last_failure {
                return stale_or_error(&state.snapshot, error.clone());
            }
            return state
                .snapshot
                .clone()
                .ok_or_else(|| crate::i18n::label("deerflow.catalog.not_ready").into());
        }
        if let Some((attempt, error)) = &state.last_failure
            && attempt.elapsed() < FAILURE_COOLDOWN
        {
            return stale_or_error(&state.snapshot, error.clone());
        }
        if !force
            && let Some(snapshot) = &state.snapshot
            && !snapshot.stale
            && !expired(snapshot.fetched_at)
        {
            return Ok(snapshot.clone());
        }
        state.in_flight = true;
        let previous = state.snapshot.clone();
        let validators = state.validators.clone();
        drop(state);

        let fetched = fetch(&validators).and_then(|response| {
            let fetched_at = unix_time();
            let (catalog, validators, written) = match response {
                Download::Updated(catalog, source, validators) => {
                    let written = self.path.as_deref().map(|path| {
                        write_cache(
                            path,
                            &CacheFile {
                                version: 1,
                                fetched_at,
                                validators: validators.clone(),
                                source,
                            },
                        )
                    });
                    (Arc::new(catalog), validators, written)
                }
                Download::Unchanged(current) => {
                    let Some(previous) = previous else {
                        return Err(crate::i18n::label("deerflow.catalog.missing_cache").into());
                    };
                    let updated = validators.updated_by(current);
                    let written = self.path.as_deref().map(|path| {
                        update_cache_validation(
                            path,
                            previous.fetched_at,
                            &validators,
                            fetched_at,
                            &updated,
                        )
                    });
                    (previous.catalog, updated, written)
                }
            };
            // If disk persistence failed, request a full copy next time so a
            // repaired/missing cache can recover even when the server's ETag
            // never changes. Memory-only installations can still use 304.
            let validators = if written.as_ref().is_some_and(Result::is_err) {
                Validators::default()
            } else {
                validators
            };
            let warning = written
                .unwrap_or_else(|| Err(crate::i18n::label("deerflow.catalog.no_directory").into()))
                .err();
            Ok((
                CatalogSnapshot {
                    catalog,
                    fetched_at,
                    stale: false,
                    warning,
                },
                validators,
            ))
        });

        let mut state = self.lock();
        let result = match fetched {
            Ok((snapshot, validators)) => {
                state.snapshot = Some(snapshot.clone());
                state.validators = validators;
                state.last_failure = None;
                Ok(snapshot)
            }
            Err(error) => {
                state.last_failure = Some((Instant::now(), error.clone()));
                let result = stale_or_error(&state.snapshot, error);
                if let Ok(snapshot) = &result {
                    state.snapshot = Some(snapshot.clone());
                }
                result
            }
        };
        state.in_flight = false;
        self.completed.notify_all();
        result
    }
}

fn stale_or_error(
    snapshot: &Option<CatalogSnapshot>,
    error: String,
) -> Result<CatalogSnapshot, String> {
    let warning = tr!("deerflow.catalog.cooldown", error = error);
    match snapshot {
        Some(snapshot) => {
            let mut snapshot = snapshot.clone();
            snapshot.stale = true;
            snapshot.warning = Some(tr!("deerflow.catalog.previous", warning = warning));
            Ok(snapshot)
        }
        None => Err(warning),
    }
}

fn unix_time() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

fn expired(fetched_at: u64) -> bool {
    until_expiry(fetched_at, unix_time()).is_zero()
}

fn until_expiry(fetched_at: u64, now: u64) -> Duration {
    if fetched_at == 0 || fetched_at > now {
        return Duration::ZERO;
    }
    CACHE_TTL.saturating_sub(Duration::from_secs(now - fetched_at))
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
struct Validators {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    etag: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    last_modified: Option<String>,
}

impl Validators {
    fn updated_by(&self, validating: Self) -> Self {
        Self {
            etag: validating.etag.or_else(|| self.etag.clone()),
            last_modified: validating
                .last_modified
                .or_else(|| self.last_modified.clone()),
        }
    }
}

enum Download {
    Updated(Catalog, Value, Validators),
    Unchanged(Validators),
}

fn download(
    daemon: &waku_client::DaemonSupervisor,
    validators: &Validators,
) -> Result<Download, String> {
    let response = daemon
        .client()
        .request_with_timeout(
            uuid::Uuid::nil(),
            uuid::Uuid::nil(),
            waku_client::Command::DeerFlow {
                operation: "download-models-dev".into(),
                input: serde_json::json!(validators),
            },
            Duration::from_secs(60),
        )
        .map_err(|error| error.to_string())?;
    let waku_client::ResponsePayload::DeerFlow { data } = response else {
        return Err(crate::i18n::label("deerflow.catalog.invalid_response").into());
    };
    decode_download(data, validators)
}

fn decode_download(data: Value, requested: &Validators) -> Result<Download, String> {
    let new_validators = serde_json::from_value(data["validators"].clone())
        .map_err(|_| crate::i18n::label("deerflow.catalog.invalid_tag").to_string())?;
    if data["unchanged"] == true {
        if requested.etag.is_none() && requested.last_modified.is_none() {
            return Err(crate::i18n::label("deerflow.catalog.unexpected_status").into());
        }
        return Ok(Download::Unchanged(new_validators));
    }
    let body = data["body"].as_str().ok_or(crate::i18n::label("deerflow.catalog.empty_response"))?;
    if body.len() > MAX_BYTES.div_ceil(3) * 4 {
        return Err(crate::i18n::label("deerflow.catalog.oversize").into());
    }
    let mut bytes = base64::engine::general_purpose::STANDARD
        .decode(body)
        .map_err(|_| crate::i18n::label("deerflow.catalog.encoding").to_string())?;
    if bytes.len() > MAX_BYTES {
        return Err(crate::i18n::label("deerflow.catalog.oversize").into());
    }
    if data["gzip"] == true {
        bytes = read_bounded(flate2::read::MultiGzDecoder::new(bytes.as_slice()))
            .map_err(|_| crate::i18n::label("deerflow.catalog.read_failed").to_string())?;
    }
    let source: Value =
        serde_json::from_slice(&bytes).map_err(|_| crate::i18n::label("deerflow.catalog.invalid_json").to_string())?;
    let catalog = parse_catalog(&source)?;
    Ok(Download::Updated(catalog, source, new_validators))
}

fn read_bounded(reader: impl Read) -> std::io::Result<Vec<u8>> {
    let mut bytes = Vec::new();
    reader.take(MAX_BYTES as u64 + 1).read_to_end(&mut bytes)?;
    if bytes.len() > MAX_BYTES {
        return Err(std::io::Error::other("model catalog too large"));
    }
    Ok(bytes)
}

fn parse_catalog(source: &Value) -> Result<Catalog, String> {
    let providers = source
        .as_object()
        .ok_or_else(|| crate::i18n::label("deerflow.catalog.incompatible").to_string())?;
    let mut catalog = Catalog::default();
    for (provider_id, provider) in providers {
        if !valid_identifier(provider_id) {
            continue;
        }
        let Some(models) = provider.get("models").and_then(Value::as_object) else {
            continue;
        };
        let provider_name = display_name(provider.get("name"), provider_id);
        let provider_api = provider.get("api").and_then(parse_api);
        for (model_id, model) in models {
            if !valid_identifier(model_id) || !model.is_object() {
                continue;
            }
            // An explicit model-level endpoint wins. A malformed override must
            // never silently associate this model with the provider's endpoint.
            let api = match model.get("provider") {
                None => provider_api.clone(),
                Some(override_provider) => {
                    let Some(override_provider) = override_provider.as_object() else {
                        continue;
                    };
                    match override_provider.get("api") {
                        None => provider_api.clone(),
                        Some(value) => {
                            let Some(api) = parse_api(value) else {
                                continue;
                            };
                            Some(api)
                        }
                    }
                }
            };
            let limit = |field| {
                model
                    .pointer(field)
                    .and_then(Value::as_u64)
                    .filter(|size| (1..=1 << 30).contains(size))
            };
            let supports_vision = model
                .pointer("/modalities/input")
                .and_then(Value::as_array)
                .filter(|inputs| !inputs.is_empty() && inputs.iter().all(Value::is_string))
                .map(|inputs| {
                    inputs.iter().filter_map(Value::as_str).any(|input| {
                        input == "image"
                            || input
                                .strip_prefix("image/")
                                .is_some_and(|kind| !kind.is_empty())
                    })
                });
            // A reasoning boolean says nothing about the accepted effort values.
            let mut reasoning_efforts = Vec::new();
            if let Some(options) = model.get("reasoning_options").and_then(Value::as_array) {
                for option in options {
                    if option.get("type").and_then(Value::as_str) != Some("effort") {
                        continue;
                    }
                    if let Some(values) = option.get("values").and_then(Value::as_array) {
                        for value in values.iter().filter_map(Value::as_str) {
                            if valid_identifier(value)
                                && value.len() <= 64
                                && !reasoning_efforts.iter().any(|old| old == value)
                            {
                                reasoning_efforts.push(value.to_owned());
                            }
                        }
                    }
                }
            }
            catalog.entries.push(CatalogEntry {
                provider_id: provider_id.clone(),
                provider_name: provider_name.clone(),
                model_id: model_id.clone(),
                canonical_id: model
                    .get("canonical_model_id")
                    .and_then(Value::as_str)
                    .filter(|id| valid_identifier(id))
                    .map(str::to_owned),
                name: display_name(model.get("name"), model_id),
                api,
                context_window: limit("/limit/context"),
                max_supported_output_tokens: limit("/limit/output"),
                supports_vision,
                reasoning_efforts,
            });
        }
    }
    if catalog.entries.is_empty() {
        return Err(crate::i18n::label("deerflow.catalog.empty").into());
    }
    catalog.entries.sort_by(|a, b| a.model_id.cmp(&b.model_id));
    Ok(catalog)
}

fn valid_identifier(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 256
        && !value.chars().any(char::is_whitespace)
        && !value.chars().any(char::is_control)
}

fn parse_api(value: &Value) -> Option<String> {
    let api = value.as_str()?;
    let url = url::Url::parse(api).ok()?;
    (matches!(url.scheme(), "https" | "http")
        && url.host_str().is_some()
        && url.username().is_empty()
        && url.password().is_none()
        && api.len() <= 4096)
        .then(|| api.to_owned())
}

fn display_name(value: Option<&Value>, fallback: &str) -> String {
    value
        .and_then(Value::as_str)
        .filter(|name| {
            !name.trim().is_empty() && name.len() <= 4096 && !name.chars().any(char::is_control)
        })
        .unwrap_or(fallback)
        .to_owned()
}

#[derive(Serialize, Deserialize)]
struct CacheFile {
    version: u32,
    fetched_at: u64,
    #[serde(default)]
    validators: Validators,
    source: Value,
}

fn read_cache_file(path: &Path) -> Option<CacheFile> {
    let file = File::open(path).ok()?;
    if file.metadata().ok()?.len() > MAX_BYTES as u64 {
        return None;
    }
    let bytes = read_bounded(file).ok()?;
    let cache: CacheFile = serde_json::from_slice(&bytes).ok()?;
    if cache.version != 1 || cache.fetched_at == 0 {
        return None;
    }
    Some(cache)
}

fn read_cache(path: &Path) -> Option<(CatalogSnapshot, Validators)> {
    let cache = read_cache_file(path)?;
    Some((
        CatalogSnapshot {
            catalog: Arc::new(parse_catalog(&cache.source).ok()?),
            fetched_at: cache.fetched_at,
            stale: expired(cache.fetched_at),
            warning: None,
        },
        cache.validators,
    ))
}

// Retain the exact validated source on disk rather than keeping the large
// upstream JSON alive next to the parsed, indexed model table in memory.
fn update_cache_validation(
    path: &Path,
    previous_time: u64,
    previous: &Validators,
    fetched_at: u64,
    current: &Validators,
) -> Result<(), String> {
    let mut cache = read_cache_file(path)
        .filter(|cache| cache.fetched_at == previous_time && &cache.validators == previous)
        .ok_or_else(|| crate::i18n::label("deerflow.catalog.cache_changed").to_string())?;
    cache.fetched_at = fetched_at;
    cache.validators = current.clone();
    write_cache(path, &cache)
}

fn write_cache(path: &Path, cache: &CacheFile) -> Result<(), String> {
    let persist = || -> Result<(), Box<dyn std::error::Error>> {
        let bytes = serde_json::to_vec(cache)?;
        if bytes.len() > MAX_BYTES {
            return Err("cache too large".into());
        }
        let parent = path.parent().ok_or("missing cache parent")?;
        fs::create_dir_all(parent)?;
        let mut temporary = tempfile::Builder::new()
            .prefix(".catalog-")
            .tempfile_in(parent)?;
        temporary.write_all(&bytes)?;
        temporary.as_file().sync_all()?;
        temporary.persist(path)?;
        Ok(())
    };
    persist().map_err(|_| crate::i18n::label("deerflow.catalog.write_failed").into())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::VecDeque;
    use std::thread;

    fn fixture() -> Value {
        serde_json::json!({
            "vendor": {
                "name": "Vendor",
                "api": "https://api.example.test/v1",
                "models": {
                    "vision-model": {
                        "name": "Vision Model",
                        "limit": { "context": 128000, "output": 8192 },
                        "modalities": { "input": ["text", "image/png"] },
                        "reasoning": true,
                        "reasoning_options": [
                            { "type": "toggle" },
                            { "type": "effort", "values": ["minimal", "low", "high", "high", 4] }
                        ],
                        "future_field": { "ignored": true }
                    },
                    "text-model": {
                        "reasoning": true,
                        "modalities": { "input": ["text"] }
                    }
                }
            }
        })
    }

    #[test]
    fn parses_capabilities_without_inventing_reasoning_controls() {
        let catalog = parse_catalog(&fixture()).unwrap();
        let vision = catalog
            .entries
            .iter()
            .find(|entry| entry.model_id == "vision-model")
            .unwrap();
        assert_eq!(vision.provider_id, "vendor");
        assert_eq!(vision.provider_name, "Vendor");
        assert_eq!(vision.name, "Vision Model");
        assert_eq!(vision.api.as_deref(), Some("https://api.example.test/v1"));
        assert_eq!(vision.context_window, Some(128000));
        assert_eq!(vision.max_supported_output_tokens, Some(8192));
        assert_eq!(vision.supports_vision, Some(true));
        // The mapping layer, not the catalog reader, intersects runtime values.
        assert_eq!(vision.reasoning_efforts, ["minimal", "low", "high"]);
        let text = catalog
            .entries
            .iter()
            .find(|entry| entry.model_id == "text-model")
            .unwrap();
        assert_eq!(text.supports_vision, Some(false));
        assert_eq!(text.context_window, None);
        assert!(text.reasoning_efforts.is_empty());
    }

    #[test]
    fn model_endpoint_override_wins_and_invalid_overrides_do_not_fall_back() {
        let source = serde_json::json!({
            "vendor": {
                "api": "https://api.vendor.test/v1",
                "models": {
                    "inherited": {},
                    "unknown-provider-field": {"provider":{"future_field":true}},
                    "overridden": {"provider":{"api":"https://proxy.vendor.test/v1"}},
                    "bad-url": {"provider":{"api":"not-a-url"}},
                    "credentials": {"provider":{"api":"https://secret@api.vendor.test/v1"}},
                    "bad-type": {"provider":{"api":false}},
                    "explicit-null": {"provider":{"api":null}},
                    "malformed-provider": {"provider":[]}
                }
            },
            "no-root-endpoint": {
                "models": {"override-only":{"provider":{"api":"https://standalone.vendor.test/v1"}}}
            }
        });
        let catalog = parse_catalog(&source).unwrap();
        assert_eq!(catalog.entries.len(), 4);
        let endpoint = |id: &str| {
            catalog
                .entries
                .iter()
                .find(|entry| entry.model_id == id)
                .unwrap()
                .api
                .as_deref()
        };
        assert_eq!(endpoint("inherited"), Some("https://api.vendor.test/v1"));
        assert_eq!(
            endpoint("unknown-provider-field"),
            Some("https://api.vendor.test/v1")
        );
        assert_eq!(endpoint("overridden"), Some("https://proxy.vendor.test/v1"));
        assert_eq!(
            endpoint("override-only"),
            Some("https://standalone.vendor.test/v1")
        );
    }

    #[test]
    fn isolates_bad_entries_and_fields_and_recognizes_legacy_images() {
        let source = serde_json::json!({
            "malformed-provider": [],
            "vendor": {
                "name": false,
                "api": "https://secret@example.test/v1",
                "models": {
                    "bad-entry": [],
                    "invalid id": {},
                    "missing": {},
                    "invalid": {
                        "name": 7,
                        "limit": {"context": -4},
                        "modalities": {"input": ["image", 7]},
                        "reasoning_options": [{"type":"effort", "values": "high"}]
                    },
                    "fractional": {"limit":{"context":1.5}},
                    "huge": {"limit":{"context":1073741825}},
                    "legacy": {"modalities":{"input":["image"]}},
                    "mime": {"modalities":{"input":["image/*"]}}
                }
            }
        });
        let catalog = parse_catalog(&source).unwrap();
        assert_eq!(catalog.entries.len(), 6);
        for entry in &catalog.entries {
            assert_eq!(entry.provider_name, "vendor");
            assert!(entry.api.is_none());
            assert!(entry.context_window.is_none());
            assert_eq!(
                entry.supports_vision,
                if matches!(entry.model_id.as_str(), "legacy" | "mime") {
                    Some(true)
                } else {
                    None
                }
            );
        }
        assert!(parse_catalog(&serde_json::json!([])).is_err());
        assert!(parse_catalog(&serde_json::json!({})).is_err());
    }

    #[test]
    fn cache_round_trip_and_invalid_cache_do_not_create_capabilities() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("catalog.json");
        assert!(read_cache(&path).is_none());
        let fresh =
            serde_json::json!({"version": 1, "fetched_at": unix_time(), "source": fixture()});
        fs::write(&path, serde_json::to_vec(&fresh).unwrap()).unwrap();
        let (snapshot, validators) = read_cache(&path).unwrap();
        assert!(!snapshot.stale);
        assert_eq!(validators, Validators::default());
        let old = unix_time() - CACHE_TTL.as_secs() - 1;
        write_fixture(&path, old);
        let (cached, _) = read_cache(&path).unwrap();
        assert!(cached.stale);
        assert_eq!(cached.fetched_at, old);
        fs::write(&path, b"broken").unwrap();
        assert!(read_cache(&path).is_none());
        let file = File::create(&path).unwrap();
        file.set_len(MAX_BYTES as u64 + 1).unwrap();
        assert!(read_cache(&path).is_none());
        assert!(expired(unix_time() + 1000));
    }

    fn write_fixture(path: &Path, fetched_at: u64) {
        write_cache(
            path,
            &CacheFile {
                version: 1,
                fetched_at,
                validators: Validators::default(),
                source: fixture(),
            },
        )
        .unwrap();
    }

    struct Reply {
        status: u16,
        body: Vec<u8>,
        gzip: bool,
        delay: Duration,
        validators: Validators,
    }

    impl Reply {
        fn json(value: Value) -> Self {
            Self {
                status: 200,
                body: serde_json::to_vec(&value).unwrap(),
                gzip: false,
                delay: Duration::ZERO,
                validators: Validators::default(),
            }
        }
    }

    #[derive(Clone)]
    struct Server {
        replies: Arc<Mutex<VecDeque<Reply>>>,
        received: Arc<Mutex<Vec<Validators>>>,
    }

    impl Server {
        fn start(replies: Vec<Reply>) -> Self {
            Self {
                replies: Arc::new(Mutex::new(replies.into())),
                received: Default::default(),
            }
        }

        fn fetch(&self, validators: &Validators) -> Result<Download, String> {
            self.received.lock().unwrap().push(validators.clone());
            let reply = self
                .replies
                .lock()
                .unwrap()
                .pop_front()
                .expect("unexpected catalog request");
            thread::sleep(reply.delay);
            if reply.status != 200 && reply.status != 304 {
                return Err(format!("HTTP {}", reply.status));
            }
            decode_download(
                serde_json::json!({
                    "validators": reply.validators, "unchanged": reply.status == 304,
                    "body": base64::engine::general_purpose::STANDARD.encode(reply.body), "gzip": reply.gzip,
                }),
                validators,
            )
        }

        fn service(&self, path: PathBuf) -> TestService {
            TestService {
                cache: CatalogService::new(Some(path)),
                server: self.clone(),
            }
        }
    }

    struct TestService {
        cache: CatalogService,
        server: Server,
    }

    impl std::ops::Deref for TestService {
        type Target = CatalogService;
        fn deref(&self) -> &Self::Target {
            &self.cache
        }
    }

    impl TestService {
        fn refresh(&self, force: bool) -> Result<CatalogSnapshot, String> {
            self.cache
                .refresh_with(force, |validators| self.server.fetch(validators))
        }
    }

    #[test]
    fn compressed_catalog_provides_both_token_limits() {
        let mut reply = Reply::json(fixture());
        let mut encoder = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
        encoder.write_all(&reply.body).unwrap();
        reply.body = encoder.finish().unwrap();
        reply.gzip = true;
        let server = Server::start(vec![reply]);
        let Download::Updated(catalog, _, _) = server.fetch(&Validators::default()).unwrap() else {
            panic!("expected a full catalog")
        };
        let row = &catalog.by_id("vision-model")[0];
        assert_eq!(
            (row.context_window, row.max_supported_output_tokens),
            (Some(128000), Some(8192))
        );
    }

    #[test]
    fn fresh_cache_avoids_network_and_failed_refresh_preserves_last_good() {
        let server = Server::start(vec![
            Reply::json(fixture()),
            Reply {
                status: 503,
                ..Reply::json(fixture())
            },
            Reply::json(fixture()),
        ]);
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("catalog.json");
        let service = server.service(path.clone());
        assert!(service.load_cached().is_none());
        let first = service.refresh(false).unwrap();
        let disk = fs::read(&path).unwrap();
        assert_eq!(server.received.lock().unwrap().len(), 1);
        assert!(Arc::ptr_eq(
            &first.catalog,
            &service.refresh(false).unwrap().catalog
        ));
        assert_eq!(server.received.lock().unwrap().len(), 1);
        let failed = service.refresh(true).unwrap();
        assert!(failed.stale);
        assert!(failed.warning.unwrap().contains("503"));
        assert_eq!(failed.fetched_at, first.fetched_at);
        assert_eq!(disk, fs::read(&path).unwrap());
        // Forced refresh cannot hammer an unavailable endpoint.
        assert!(service.refresh(true).unwrap().stale);
        assert_eq!(server.received.lock().unwrap().len(), 2);
        assert!(service.load_cached().unwrap().stale);
        // Once the cooldown expires, even a previously fresh snapshot retries.
        service.lock().last_failure.as_mut().unwrap().0 =
            Instant::now() - FAILURE_COOLDOWN - Duration::from_secs(1);
        assert!(!service.refresh(false).unwrap().stale);
        assert_eq!(server.received.lock().unwrap().len(), 3);
        assert!(server.service(path).load_cached().is_some());
    }

    #[test]
    fn invalid_and_oversized_responses_never_replace_valid_disk_cache() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("catalog.json");
        write_fixture(&path, unix_time());
        let disk = fs::read(&path).unwrap();
        let replies = vec![
            Reply {
                body: b"bad json".to_vec(),
                ..Reply::json(fixture())
            },
            Reply::json(serde_json::json!({})),
            Reply {
                body: vec![b'x'; MAX_BYTES + 1],
                ..Reply::json(fixture())
            },
        ];
        for reply in replies {
            let server = Server::start(vec![reply]);
            let result = server.service(path.clone()).refresh(true).unwrap();
            assert!(result.stale);
            assert!(result.warning.is_some());
            assert_eq!(disk, fs::read(&path).unwrap());
        }
        let reader = std::io::repeat(b'x').take(MAX_BYTES as u64 + 1);
        assert!(read_bounded(reader).is_err());
    }

    #[test]
    fn failed_download_cools_down_without_a_cache() {
        let server = Server::start(vec![Reply {
            status: 502,
            ..Reply::json(fixture())
        }]);
        let directory = tempfile::tempdir().unwrap();
        let service = server.service(directory.path().join("catalog.json"));
        assert!(service.refresh(false).unwrap_err().contains("502"));
        assert!(service.refresh(true).is_err());
        assert_eq!(server.received.lock().unwrap().len(), 1);
    }

    #[test]
    fn disk_failure_keeps_successful_data_in_memory() {
        let server = Server::start(vec![
            Reply {
                validators: Validators {
                    etag: Some("\"v1\"".into()),
                    last_modified: None,
                },
                ..Reply::json(fixture())
            },
            Reply::json(fixture()),
        ]);
        let directory = tempfile::tempdir().unwrap();
        let blocked = directory.path().join("parent-is-file");
        fs::write(&blocked, b"keep").unwrap();
        let service = server.service(blocked.join("catalog.json"));
        let result = service.refresh(false).unwrap();
        assert!(!result.stale);
        assert!(result.warning.unwrap().contains("cache"));
        assert_eq!(result.catalog.entries.len(), 2);
        assert!(service.refresh(false).is_ok());
        assert_eq!(server.received.lock().unwrap().len(), 1);
        assert_eq!(fs::read(&blocked).unwrap(), b"keep");
        fs::remove_file(&blocked).unwrap();
        assert!(service.refresh(true).unwrap().warning.is_none());
        assert!(read_cache(&blocked.join("catalog.json")).is_some());
        assert!(server.received.lock().unwrap()[1].etag.is_none());
    }

    #[test]
    fn concurrent_force_refreshes_share_one_successful_download() {
        let server = Server::start(vec![Reply {
            delay: Duration::from_millis(150),
            ..Reply::json(fixture())
        }]);
        let directory = tempfile::tempdir().unwrap();
        let service = Arc::new(server.service(directory.path().join("catalog.json")));
        let barrier = Arc::new(std::sync::Barrier::new(5));
        let workers: Vec<_> = (0..4)
            .map(|_| {
                let service = service.clone();
                let barrier = barrier.clone();
                thread::spawn(move || {
                    barrier.wait();
                    service.refresh(true)
                })
            })
            .collect();
        barrier.wait();
        let results: Vec<_> = workers
            .into_iter()
            .map(|worker| worker.join().unwrap())
            .collect();
        assert_eq!(server.received.lock().unwrap().len(), 1);
        let cached = service.load_cached().unwrap();
        for result in results {
            assert!(Arc::ptr_eq(&cached.catalog, &result.unwrap().catalog));
        }
    }

    #[test]
    fn revalidation_renews_disk_timestamp_and_uses_saved_validators_after_restart() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("catalog.json");
        let server = Server::start(vec![
            Reply {
                validators: Validators {
                    etag: Some("\"v1\"".into()),
                    last_modified: Some("Wed, 21 Oct 2015 07:28:00 GMT".into()),
                },
                ..Reply::json(fixture())
            },
            Reply {
                status: 304,
                validators: Validators {
                    etag: Some("\"v2\"".into()),
                    last_modified: None,
                },
                body: vec![],
                ..Reply::json(fixture())
            },
            Reply {
                status: 503,
                ..Reply::json(fixture())
            },
        ]);
        let first = server.service(path.clone());
        assert!(first.next_refresh_after().is_zero());
        first.refresh(false).unwrap();
        let mut disk = read_cache_file(&path).unwrap();
        disk.fetched_at = unix_time() - CACHE_TTL.as_secs();
        write_cache(&path, &disk).unwrap();
        let restarted = server.service(path.clone());
        assert!(restarted.next_refresh_after().is_zero());
        let old = restarted.load_cached().unwrap();
        let renewed = restarted.refresh(false).unwrap();
        assert!(Arc::ptr_eq(&old.catalog, &renewed.catalog));
        assert!(!renewed.stale && renewed.warning.is_none());
        assert!(renewed.fetched_at > old.fetched_at);
        assert!(restarted.next_refresh_after() >= CACHE_TTL - Duration::from_secs(2));
        let persisted = read_cache_file(&path).unwrap();
        assert_eq!(persisted.source, fixture());
        assert_eq!(persisted.fetched_at, renewed.fetched_at);
        assert_eq!(persisted.validators.etag.as_deref(), Some("\"v2\""));
        assert_eq!(
            persisted.validators.last_modified,
            disk.validators.last_modified
        );
        let reloaded = server.service(path);
        assert!(reloaded.refresh(true).unwrap().stale);
        assert!(reloaded.next_refresh_after() >= FAILURE_COOLDOWN - Duration::from_secs(2));
        let requests = server.received.lock().unwrap();
        assert_eq!(requests[0], Validators::default());
        assert_eq!(requests[1], disk.validators);
        assert_eq!(requests[2], persisted.validators);
    }

    #[test]
    fn automatic_due_time_uses_the_last_success_instead_of_the_startup_time() {
        let now = 1_000_000;
        assert_eq!(CACHE_TTL, Duration::from_secs(12 * 60 * 60));
        assert_eq!(
            until_expiry(now - 11 * 60 * 60, now),
            Duration::from_secs(60 * 60)
        );
        for stamp in [0, now + 1, now - 12 * 60 * 60, now - 13 * 60 * 60] {
            assert!(until_expiry(stamp, now).is_zero());
        }
    }

    #[test]
    fn unconditional_304_does_not_create_a_catalog_or_refresh_legacy_cache() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("catalog.json");
        let server = Server::start(vec![
            Reply {
                status: 304,
                ..Reply::json(fixture())
            },
            Reply {
                status: 304,
                ..Reply::json(fixture())
            },
        ]);
        let first = server.service(path.clone());
        assert!(first.refresh(false).unwrap_err().contains("304"));
        assert!(!path.exists());
        write_fixture(&path, unix_time() - CACHE_TTL.as_secs());
        let old = fs::read(&path).unwrap();
        assert!(server.service(path.clone()).refresh(false).unwrap().stale);
        assert_eq!(fs::read(path).unwrap(), old);
    }
}
