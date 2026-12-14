//! Shared wire identities and single-page navigation; no desktop or I/O dependencies.
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
pub(super) struct Target {
    pub(super) source_id: String,
    pub(super) source_identity: String,
    pub(super) name: String,
    pub(super) scope: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub(super) workspace: String,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
pub(super) struct Head {
    pub(super) version: String,
    pub(super) state_version: u64,
    pub(super) exists: bool,
    pub(super) enabled: bool,
    pub(super) managed: bool,
}

pub(super) fn digest(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c))
}

/// Use the first usable timestamp, so an update time takes precedence over a
/// creation time. Go's zero time represents unavailable metadata as well.
pub(super) fn first_timestamp<'a>(
    values: impl IntoIterator<Item = &'a Value>,
) -> Option<chrono::DateTime<chrono::FixedOffset>> {
    values.into_iter().find_map(|value| {
        chrono::DateTime::parse_from_rfc3339(value.as_str()?)
            .ok()
            .filter(|time| {
                time.timestamp() != -62_135_596_800 || time.timestamp_subsec_nanos() != 0
            })
    })
}

/// Sort bounded response pages once when received, never during rendering.
/// Stable ties preserve the service's pagination order; unknown times go last.
pub(super) fn sort_recent_first<T>(
    rows: &mut [T],
    timestamp: impl Fn(&T) -> Option<chrono::DateTime<chrono::FixedOffset>>,
) {
    rows.sort_by_cached_key(|row| std::cmp::Reverse(timestamp(row)));
}

// Navigation commits only after a valid response. Keep one page and a bounded
// cursor stack instead of accumulating history on the render path.
#[derive(Default)]
pub(super) struct PageNav {
    query: Value,
    cursor: String,
    previous: Vec<String>,
    next: String,
    cursor_field: String,
}

impl PageNav {
    pub(super) fn page_number(&self) -> usize {
        self.previous.len() + 1
    }

    pub(super) fn current_request(&self) -> Option<Value> {
        if !self.query.is_object() {
            return None;
        }
        let mut request = self.query.clone();
        if !self.cursor.is_empty() {
            request[&self.cursor_field] = json!(self.cursor);
        }
        Some(request)
    }

    pub(super) fn accept(
        &mut self,
        request: &Value,
        next: &str,
        field: &str,
    ) -> anyhow::Result<()> {
        anyhow::ensure!(
            next.len() <= 2048,
            crate::i18n::label("deerflow.skill_contract.cursor_long")
        );
        let cursor = request[field].as_str().unwrap_or("");
        let mut query = request.clone();
        query
            .as_object_mut()
            .ok_or_else(|| {
                anyhow::anyhow!(crate::i18n::label(
                    "deerflow.skill_contract.invalid_request"
                ))
            })?
            .remove(field);
        if cursor.is_empty() {
            self.previous.clear();
        } else {
            anyhow::ensure!(
                query == self.query && field == self.cursor_field,
                crate::i18n::label("deerflow.skill_contract.changed")
            );
            if cursor == self.next && cursor != self.cursor {
                anyhow::ensure!(
                    self.previous.len() < 1000,
                    crate::i18n::label("deerflow.skill_contract.limit")
                );
                self.previous.push(self.cursor.clone());
            } else if self.previous.last().is_some_and(|value| value == cursor) {
                self.previous.pop();
            } else {
                anyhow::ensure!(
                    cursor == self.cursor,
                    crate::i18n::label("deerflow.skill_contract.cursor_changed")
                );
            }
        }
        self.query = query;
        self.cursor = cursor.to_owned();
        self.next = next.to_owned();
        self.cursor_field = field.to_owned();
        Ok(())
    }

    pub(super) fn request(&self, next: bool) -> Option<Value> {
        let cursor = if next {
            &self.next
        } else {
            self.previous.last()?
        };
        if next && cursor.is_empty() {
            return None;
        }
        let mut request = self.query.clone();
        if !cursor.is_empty() {
            request[&self.cursor_field] = json!(cursor);
        }
        Some(request)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn recent_first_compares_instants_and_keeps_unknown_times_stable() {
        let mut rows = vec![
            json!({"id":"unknown-first"}),
            json!({"id":"fraction-short","updated_at":"2026-10-30T08:00:00.1Z"}),
            json!({"id":"offset-newest","updated_at":"2026-10-30T07:30:00-01:00"}),
            json!({"id":"fraction-long","updated_at":"2026-10-30T08:00:00.12Z"}),
            json!({"id":"same-instant","updated_at":"2026-10-30T16:00:00.120+08:00"}),
            json!({"id":"invalid","updated_at":"not a date"}),
            json!({"id":"zero","updated_at":"0001-01-01T00:00:00Z"}),
            json!({"id":"created-fallback","updated_at":"invalid","created_at":"2026-10-30T08:01:00Z"}),
            json!({"id":"zero-fallback","updated_at":"0001-01-01T00:00:00Z","created_at":"2026-10-30T08:02:00Z"}),
        ];
        sort_recent_first(&mut rows, |row| {
            first_timestamp([&row["updated_at"], &row["created_at"]])
        });
        assert_eq!(
            rows.iter()
                .map(|row| row["id"].as_str().unwrap())
                .collect::<Vec<_>>(),
            [
                "offset-newest",
                "zero-fallback",
                "created-fallback",
                "fraction-long",
                "same-instant",
                "fraction-short",
                "unknown-first",
                "invalid",
                "zero"
            ]
        );
    }

    #[test]
    fn page_navigation_keeps_query_and_commits_only_valid_cursors() {
        let mut nav = PageNav::default();
        let first = json!({"operation":"skill.learning.patterns", "session_id":"a", "limit":20});
        assert!(nav.request(true).is_none());
        nav.accept(&first, "next", "cursor").unwrap();
        let next = nav.request(true).unwrap();
        nav.accept(&next, "third", "cursor").unwrap();
        assert_eq!(nav.request(false).unwrap(), first);
        let mut wrong = nav.request(true).unwrap();
        wrong["session_id"] = json!("b");
        assert!(nav.accept(&wrong, "", "cursor").is_err());
        assert_eq!(nav.request(true).unwrap()["cursor"], "third");
        assert!(nav.accept(&next, &"x".repeat(2049), "cursor").is_err());
        nav.accept(&first, "next", "cursor").unwrap();
        assert!(nav.request(false).is_none());
    }

    #[test]
    fn refreshing_current_page_preserves_filters_and_navigation() {
        let mut nav = PageNav::default();
        assert!(nav.current_request().is_none());
        let first = json!({"operation":"proposal.list", "status":"pending_review", "needs_attention":true, "source_id":"local", "name":"test", "limit":20});
        nav.accept(&first, "next", "cursor").unwrap();
        assert_eq!(nav.current_request(), Some(first.clone()));
        let second = nav.request(true).unwrap();
        nav.accept(&second, "third", "cursor").unwrap();
        assert_eq!(nav.current_request(), Some(second.clone()));
        nav.accept(&nav.current_request().unwrap(), "new-next", "cursor")
            .unwrap();
        assert_eq!(nav.page_number(), 2);
        assert_eq!(nav.request(false), Some(first));
        assert_eq!(nav.request(true).unwrap()["cursor"], "new-next");
        assert_eq!(nav.current_request(), Some(second));
    }
}
