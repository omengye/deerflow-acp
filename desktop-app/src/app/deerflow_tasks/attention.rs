//! Local display state only. Never consumes a provider notification, resumes a
//! run, or records an approval. A complete initial snapshot is the baseline.
use super::*;

#[derive(Default)]
pub(super) struct Attention {
    pub(super) baseline: bool,
    pub(super) opening: Option<Key>,
    unread: HashMap<Key, (String, u64)>,
    groups: HashSet<Key>,
    incomplete: bool,
}

impl Attention {
    pub(super) fn observe(&mut self, key: &Key, prior: Option<&Node>, next: &Node) {
        if next.depth != 1 || next.task_id.is_empty() {
            return;
        }
        if !is_terminal(&next.status) {
            self.unread.remove(key);
        } else if prior.map_or(self.baseline, |old| {
            !is_terminal(&old.status)
                || old.task_id != next.task_id
                || old.status != next.status
                || old.version != next.version
        }) {
            self.unread
                .insert(key.clone(), (next.task_id.clone(), next.version));
        }
    }

    pub(super) fn rebuild(&mut self, nodes: &BTreeMap<Key, Rc<CachedNode>>) {
        self.unread.retain(|key, _| nodes.contains_key(key));
        self.groups.clear();
        self.incomplete = false;
        for (key, cached) in nodes {
            if !self.unread.contains_key(key) && !approvals::needs_approval(&cached.node) {
                continue;
            }
            let mut group = key.clone();
            let mut n = &cached.node;
            while n.depth > 1 {
                let parent = (key.0.clone(), n.parent_id.clone());
                let Some(p) = nodes.get(&parent).filter(|c| c.node.depth + 1 == n.depth) else {
                    self.incomplete = true;
                    break;
                };
                group = parent;
                n = &p.node;
            }
            self.groups.insert(group);
        }
    }

    pub(super) fn viewed(&mut self, key: &Key, n: &Node) {
        if self
            .unread
            .get(key)
            .is_some_and(|(id, v)| id == &n.task_id && *v == n.version)
        {
            self.unread.remove(key);
        }
    }

    pub(super) fn retain_anchored(&mut self, anchored: &HashSet<Key>) {
        self.unread.retain(|key, _| anchored.contains(key));
    }
}

impl TaskBrowser {
    pub(in crate::app) fn has_attention_baseline(&self) -> bool {
        self.attention.baseline
    }

    pub(in crate::app) fn bot_attention(&self) -> (usize, bool) {
        (
            self.attention.groups.len(),
            self.attention.incomplete
                || self.activity_syncing()
                || self.chat_scan.dirty
                || self.root_filter.is_none() && self.has_more && self.traversing
                || self.chat_scan.cursor.is_some()
                || !self.attention.baseline,
        )
    }

    pub(super) fn result_unread(&self, key: &Key) -> bool {
        self.attention.unread.contains_key(key)
    }
}

#[cfg(test)]
mod tests {
    use super::super::tests::{browser, load, node};
    use super::*;

    #[test]
    fn only_the_child_contributes_to_the_task_browser_badge() {
        let mut b = browser();
        let mut root = node("root/run", "", "root", 0);
        let mut child = node("child", "root/run", "background", 1);
        for n in [&mut root, &mut child] {
            n.status = "waiting_input".into();
            n.waiting = Some(
                serde_json::from_value(
                    serde_json::json!({"kind":"permission","intentCount":1,"resumable":true}),
                )
                .unwrap(),
            );
        }
        // Foreground prompts come from the runtime and the overview. The
        // chat task cache must never deduct them from a child's own badge.
        load(&mut b, vec![root.clone()]);
        assert_eq!(b.bot_attention().0, 0);
        load(&mut b, vec![root, child.clone()]);
        assert_eq!(b.bot_attention().0, 1);
        load(&mut b, vec![child]);
        assert_eq!(b.bot_attention().0, 1);
    }

    #[test]
    fn old_results_are_quiet_and_new_results_share_a_badge_with_nested_approvals() {
        let mut b = browser();
        let mut old = node("old", "root/run", "background", 1);
        old.status = "completed".into();
        let mut a = node("a", "root/run", "background", 1);
        a.task_id = "a".into();
        let mut running = node("b", "root/run", "background", 1);
        running.task_id = "b".into();
        load(&mut b, vec![old.clone(), a.clone(), running.clone()]);
        assert_eq!(b.bot_attention(), (0, false));
        a.status = "completed".into();
        a.version += 1;
        let approvals: Vec<_> = ["c", "d"]
            .map(|id| {
                let mut n = node(id, "a", "background", 2);
                n.task_id = id.into();
                n.status = "waiting_input".into();
                n.waiting = Some(
                    serde_json::from_value(
                        serde_json::json!({"kind":"permission","intentCount":1,"resumable":true}),
                    )
                    .unwrap(),
                );
                n
            })
            .into();
        let mut page = vec![old, a.clone(), running];
        page.extend(approvals);
        load(&mut b, page.clone());
        load(&mut b, page.clone());
        assert_eq!(b.bot_attention(), (1, false));
        assert!(b.result_unread(&key(&a)));
        b.attention.viewed(&key(&a), &a);
        load(&mut b, page.clone());
        assert!(!b.result_unread(&key(&a)));
        assert_eq!(b.bot_attention(), (1, false));
        b.disconnect();
        assert_eq!(b.bot_attention(), (1, true));
        b.connection = "connection".into();
        page.truncate(3);
        load(&mut b, page);
        assert_eq!(b.bot_attention().0, 0);
    }
}
