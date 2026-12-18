//! WebView2 can report an empty Source for a successfully committed data URL.
//! Match the *requested* shell to its completion by navigation ID. The script
//! also checks the live document before touching it, since dispatch is async.

use super::{PREVIEW_URL, PageLoad};

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) enum Navigation {
    #[default]
    Waiting,
    Loading(u64),
    Injecting(u64),
    Ready,
    Failed,
}

impl Navigation {
    /// None means a superseded or duplicate callback. Never let one hide a
    /// newer page or inject the file a second time.
    pub(super) fn on_load(self, event: PageLoad, url: &str) -> Option<Self> {
        match event {
            PageLoad::Started { id: Some(id) } if url == PREVIEW_URL => Some(Self::Loading(id)),
            PageLoad::Started { .. } => Some(Self::Failed),
            PageLoad::Finished { id, success } => {
                let Self::Loading(expected) = self else {
                    return None;
                };
                match id {
                    Some(id) if id != expected => None,
                    Some(id) if success && (url.is_empty() || url == PREVIEW_URL) => {
                        Some(Self::Injecting(id))
                    }
                    _ => Some(Self::Failed),
                }
            }
        }
    }

    pub(super) fn on_injected(self, id: u64, success: bool) -> Option<Self> {
        (self == Self::Injecting(id)).then_some(if success { Self::Ready } else { Self::Failed })
    }
}

#[cfg(test)]
mod tests {
    use super::Navigation::*;
    use super::*;

    fn start(id: u64) -> PageLoad {
        PageLoad::Started { id: Some(id) }
    }

    fn finish(id: u64, success: bool) -> PageLoad {
        PageLoad::Finished {
            id: Some(id),
            success,
        }
    }

    #[test]
    fn shell_load_accepts_empty_webview2_source_once() {
        let loading = Waiting.on_load(start(1), PREVIEW_URL).unwrap();
        for source in ["", PREVIEW_URL] {
            let injecting = loading.on_load(finish(1, true), source).unwrap();
            assert_eq!(injecting, Injecting(1));
            assert_eq!(injecting.on_load(finish(1, true), source), None);
            assert_eq!(injecting.on_injected(1, true), Some(Ready));
            assert_eq!(injecting.on_injected(1, false), Some(Failed));
        }
    }

    #[test]
    fn require_the_expected_shell_and_a_successful_identified_navigation() {
        assert_eq!(Waiting.on_load(start(1), "about:blank"), Some(Failed));
        assert_eq!(
            Waiting.on_load(PageLoad::Started { id: None }, PREVIEW_URL),
            Some(Failed)
        );
        assert_eq!(Failed.on_load(finish(1, true), PREVIEW_URL), None);
        assert_eq!(Loading(1).on_load(finish(1, false), ""), Some(Failed));
        assert_eq!(
            Loading(1).on_load(finish(1, true), "https://example.org"),
            Some(Failed)
        );
        assert_eq!(
            Loading(1).on_load(
                PageLoad::Finished {
                    id: None,
                    success: true
                },
                ""
            ),
            Some(Failed)
        );
    }

    #[test]
    fn reload_ignores_stale_navigation_and_script_results() {
        let current = Injecting(1).on_load(start(2), PREVIEW_URL).unwrap();
        assert_eq!(current, Loading(2));
        assert_eq!(current.on_load(finish(1, false), ""), None);
        assert_eq!(current.on_load(finish(1, true), PREVIEW_URL), None);
        assert_eq!(current.on_injected(1, false), None);
        let next = current.on_load(finish(2, true), "").unwrap();
        assert_eq!(next.on_injected(1, true), None);
        assert_eq!(next.on_injected(2, true), Some(Ready));
    }
}
