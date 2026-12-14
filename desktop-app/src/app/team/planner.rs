//! Resolve mentions against the roster without splitting or rewriting the user’s request.
use std::ops::Range;

use super::client::MemberInfo;

#[derive(Clone, Debug)]
pub(super) struct Mention {
    pub range: Range<usize>,
    pub query: String,
}

fn starts_mention(text: &str, at: usize) -> bool {
    !text[..at].ends_with(|c: char| c.is_ascii_alphanumeric() || "_.%+-@＠".contains(c))
}

pub(super) fn at_cursor(text: &str, cursor: usize) -> Option<Mention> {
    let before = text.get(..cursor)?;
    let (at, marker) = before.match_indices(['@', '＠']).next_back()?;
    let query = &before[at + marker.len()..];
    if !starts_mention(text, at)
        || !query
            .chars()
            .all(|c| c.is_alphanumeric() || "-_.".contains(c))
    {
        return None;
    }
    let tail = &text[cursor..];
    let rest = tail.trim_start_matches(|c: char| c.is_ascii_alphanumeric() || "-_".contains(c));
    Some(Mention {
        range: at..text.len() - rest.len(),
        query: query.to_lowercase(),
    })
}

pub(super) fn candidates(text: &str, cursor: usize, members: &[&MemberInfo]) -> Vec<String> {
    let Some(part) = at_cursor(text, cursor) else {
        return Vec::new();
    };
    members
        .iter()
        .filter(|m| {
            m.name.to_lowercase().starts_with(&part.query)
                || m.description.to_lowercase().contains(&part.query)
                || m.profile.to_lowercase().starts_with(&part.query)
        })
        .map(|m| m.name.clone())
        .collect()
}

fn mentions<'a>(
    text: &str,
    members: &[&'a MemberInfo],
) -> Result<Vec<(Range<usize>, &'a MemberInfo)>, String> {
    let mut result = Vec::new();
    for (at, marker) in text.match_indices(['@', '＠']) {
        if !starts_mention(text, at) {
            continue;
        }
        let start = at + marker.len();
        let tail = &text[start..];
        let member = members
            .iter()
            .copied()
            .filter(|m| {
                let len = m.name.len();
                !m.name.is_empty()
                    && tail
                        .get(..len)
                        .is_some_and(|s| s.eq_ignore_ascii_case(&m.name))
                    && !tail[len..]
                        .starts_with(|c: char| c.is_ascii_alphanumeric() || "-_".contains(c))
            })
            .max_by_key(|m| m.name.len())
            .ok_or_else(|| crate::i18n::label("deerflow.team.choose_member").to_owned())?;
        result.push((at..start + member.name.len(), member));
    }
    Ok(result)
}

/// The coordinator chooses assignments and can return to a member more than once.
/// An empty list lets it choose participants from the conversation or team.
pub(super) fn participants(body: &str, members: &[&MemberInfo]) -> Result<Vec<String>, String> {
    if members.is_empty() {
        return Err(crate::i18n::label("deerflow.team.add_first").to_owned());
    }
    let found = mentions(body, members)?;
    let mut ids = Vec::new();
    let mut end = 0;
    let mut has_request = false;
    for (range, member) in found {
        has_request |= body[end..range.start]
            .chars()
            .any(|ch| ch.is_alphanumeric());
        end = range.end;
        if !ids.contains(&member.id) {
            ids.push(member.id.clone());
        }
    }
    if !ids.is_empty()
        && !has_request
        && body[end..]
            .trim_matches(|c: char| c.is_whitespace() || ",，、:：".contains(c))
            .is_empty()
    {
        return Err(crate::i18n::label("deerflow.team.describe").to_owned());
    }
    Ok(ids)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mentions_are_participants_not_a_fixed_plan() {
        let a = MemberInfo {
            id: "a".into(),
            name: "desktop".into(),
            ..Default::default()
        };
        let b = MemberInfo {
            id: "b".into(),
            name: "gentoo".into(),
            ..Default::default()
        };
        let roster = [&a, &b];
        let body = "做一个轮流数数的游戏，数到5截止，@desktop 你先数1，@gentoo 然后轮到你";
        assert_eq!(participants(body, &roster).unwrap(), ["a", "b"]);
        assert_eq!(
            participants("＠gentoo 审核 @desktop 的方案，交回@GENTOO", &roster).unwrap(),
            ["b", "a"]
        );
        assert_eq!(
            participants("@desktop @gentoo 共同检查", &roster).unwrap(),
            ["a", "b"]
        );
        assert!(
            participants("继续核对 test@site.org", &roster)
                .unwrap()
                .is_empty()
        );
        assert!(participants("@missing 检查", &roster).is_err());
        assert!(participants("@desktop，＠gentoo", &roster).is_err());
        assert_eq!(
            candidates("查一下＠gen", "查一下＠gen".len(), &roster),
            ["gentoo"]
        );
    }
}
