use super::*;

/// The inspector can be pinned to a historical root or an approval. Read chat
/// activity on the same serial driver without changing its selection or cursor.
#[derive(Default)]
pub(super) struct ChatScan {
    request: Option<String>,
    pub(super) cursor: Option<String>,
    seen: HashSet<Key>,
    pub(super) started: Option<Instant>,
    pub(super) stale: bool,
    pub(super) dirty: bool,
}

#[cfg(test)]
mod tests {
    use super::super::tests::{browser, load, node};
    use super::*;
    use waku_protocol::deerflow_tasks::Page;

    #[test]
    fn external_work_survives_inspector_filters_and_finishes_on_a_session_snapshot() {
        let mut browser = browser();
        let mut task = node("child", "root/run", "background", 1);
        task.external = Some(
            serde_json::from_value(serde_json::json!({
                "agent": "agy", "workspace": "D:/repo"
            }))
            .unwrap(),
        );
        load(&mut browser, vec![task.clone()]);
        assert_eq!(browser.external_activity_label().as_deref(), Some(crate::i18n::label("deerflow.acp.working")));
        browser.root_filter = Some("other".into());
        browser.drop_cached_nodes();
        assert!(browser.nodes.is_empty());
        assert_eq!(browser.external_updates, vec![key(&task)]);

        let chat = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        assert!(browser.defer_completion_notification(&chat));
        let command = browser.begin_chat_scan();
        assert!(browser.is_chat_scan(&command));
        task.status = "completed".into();
        task.version += 1;
        browser
            .accept_chat_page(Response::Page(Page {
                session_id: "session".into(),
                consistency: "live_keyset".into(),
                nodes: vec![task.clone()],
                next_cursor: String::new(),
                has_more: false,
            }))
            .unwrap();
        assert!(browser.external_updates.is_empty());
        assert_eq!(browser.chat_nodes[&key(&task)].node.status, "completed");
        assert_eq!(browser.root_filter.as_deref(), Some("other"));
        assert!(browser.nodes.is_empty());
    }

    #[test]
    fn external_work_does_not_block_foreground_messages_and_disconnect_keeps_the_task() {
        let mut browser = browser();
        let mut task = node("child", "root/run", "background", 1);
        task.external = Some(
            serde_json::from_value(serde_json::json!({
                "agent": "agy", "workspace": "D:/repo"
            }))
            .unwrap(),
        );
        load(&mut browser, vec![task]);
        assert!(!browser.foreground_blocks_queue());
        browser.disconnect();
        assert_eq!(
            browser.external_activity_label().as_deref(),
            Some(crate::i18n::label("deerflow.tasks.syncing"))
        );
        assert_eq!(browser.external_updates.len(), 1);
    }
}

impl TaskBrowser {
    pub(super) fn activity_syncing(&self) -> bool {
        self.connection.is_empty() || self.chat_scan.stale
    }

    pub(super) fn chat_scan_due(&self, isolated: bool) -> bool {
        self.capabilities.tree
            && (self.chat_scan.cursor.is_some()
                || isolated && self.capabilities.status_updates && self.chat_scan.dirty
                || isolated && !self.capabilities.status_updates
                    && (self.finished_turn_at.is_some()
                        || self.live_chat_tasks > 0
                        || self.refresh_needed)
                    && self
                        .chat_scan
                        .started
                        .is_none_or(|start| start.elapsed() >= Duration::from_secs(5)))
    }

    pub(super) fn begin_chat_scan(&mut self) -> Command {
        if self.chat_scan.cursor.is_none() {
            self.chat_scan.dirty = false;
            self.chat_scan.seen.clear();
            self.chat_scan.started = Some(Instant::now());
        }
        let command = Command {
            request_id: Uuid::new_v4().to_string(),
            connection_id: self.connection.clone(),
            session_id: self.session.clone(),
            action: Action::List {
                root_id: None,
                cursor: self.chat_scan.cursor.clone(),
                limit: PAGE_SIZE,
            },
        };
        self.chat_scan.request = Some(command.request_id.clone());
        self.pending = Some(command.clone());
        command
    }

    pub(super) fn is_chat_scan(&self, command: &Command) -> bool {
        self.chat_scan.request.as_ref() == Some(&command.request_id)
    }

    pub(super) fn fail_chat_scan(&mut self) {
        self.chat_scan.request = None;
        self.chat_scan.cursor = None;
        self.chat_scan.stale = true;
        self.pending = None;
    }

    pub(super) fn accept_chat_page(&mut self, response: Response) -> anyhow::Result<()> {
        let Response::Page(page) = response else {
            anyhow::bail!(crate::i18n::label("deerflow.task_page.invalid_type"))
        };
        anyhow::ensure!(
            page.session_id == self.session
                && page.consistency == "live_keyset"
                && page.nodes.len() <= PAGE_SIZE as usize
                && page.next_cursor.len() <= 16384
                && page.has_more == !page.next_cursor.is_empty()
                && (!page.has_more || self.chat_scan.cursor.as_ref() != Some(&page.next_cursor)),
            crate::i18n::label("deerflow.task_page.invalid_chat_page")
        );
        let mut bytes = self.chat_nodes.values().map(|c| c.bytes).sum::<usize>();
        for node in page.nodes.into_iter().filter(chat_node) {
            let key = key(&node);
            let cached = Rc::new(CachedNode::parse(node, &self.session)?);
            let old = self.chat_nodes.get(&key);
            if old.is_some_and(|v| superseded(&v.node, &cached.node)) {
                self.chat_scan.seen.insert(key);
                continue;
            }
            bytes = bytes - old.map_or(0, |c| c.bytes) + cached.bytes;
            anyhow::ensure!(
                (old.is_some() || self.chat_nodes.len() < MAX_NODES) && bytes <= MAX_CACHE_BYTES,
                crate::i18n::label("deerflow.tasks.cache_full")
            );
            self.chat_scan.seen.insert(key.clone());
            self.cache_chat_node(&key, &cached);
        }
        self.chat_scan.cursor = page.has_more.then_some(page.next_cursor);
        if !page.has_more {
            let before = self.chat_nodes.len();
            self.chat_nodes
                .retain(|key, _| self.chat_scan.seen.contains(key));
            self.result_history.dirty |= before != self.chat_nodes.len();
            self.attention.baseline = true;
            self.chat_scan.stale = false;
        }
        self.pending = None;
        self.chat_scan.request = None;
        self.rebuild();
        Ok(())
    }
}
