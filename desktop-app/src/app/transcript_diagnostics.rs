//! Project legacy transcript notices without changing stored content, prompts,
//! provider text, or the byte offsets used by ACP replacements.
use super::*;
use std::borrow::Cow;
use std::sync::LazyLock;
use waku_client::Diagnostic;

struct MediaLabel {
    fallback: String,
    english: String,
}

static MEDIA: LazyLock<Vec<MediaLabel>> = LazyLock::new(|| {
    let mut labels = vec![MediaLabel {
        fallback: format!("\n\n{}\n\n", Diagnostic::ImageUnavailable),
        english: format!("\n\n{}\n\n", Diagnostic::ImageUnavailable.render("en")),
    }];
    for format in ["MP3", "WAV", "Audio"] {
        let label = Diagnostic::AudioAttachment {
            format: format.into(),
        };
        labels.push(MediaLabel {
            fallback: label.to_string(),
            english: label.render("en"),
        });
    }
    labels
});

pub(super) fn transcript_text<'a>(session: &AgentSession, message: &'a Message) -> Cow<'a, str> {
    let text = message.visible_content();
    let offsets = session.media_offsets.get(&message.id);
    if message.role == MessageRole::User && offsets.is_none() {
        return Cow::Borrowed(text);
    }
    let locale = rust_i18n::locale();
    // Ordinary English answers and code cannot contain the legacy Chinese
    // markers. Avoid template matching and repeated scans of streaming text.
    if &*locale == "en" && text.is_ascii() {
        return Cow::Borrowed(text);
    }
    if message.role == MessageRole::Assistant
        && !message.streaming
        && text.len() <= 4096
        && let Some(diagnostic) = Diagnostic::from_legacy(text)
        && !matches!(diagnostic, Diagnostic::AudioAttachment { .. })
        && message.turn_id.is_none_or(|id| {
            session
                .turns
                .iter()
                .rev()
                .find(|turn| turn.id == id)
                .is_none_or(|turn| {
                    matches!(turn.status, TurnStatus::Failed | TurnStatus::Interrupted)
                })
        })
    {
        return Cow::Owned(diagnostic.render(&locale));
    }
    // The daemon keeps the original media fallback for pre-i18n clients.
    if &*locale != "en" {
        return Cow::Borrowed(text);
    }
    localize_media(text, offsets.map(Vec::as_slice))
}

fn localize_media<'a>(text: &'a str, offsets: Option<&[usize]>) -> Cow<'a, str> {
    if let Some(offsets) = offsets {
        let mut output = String::new();
        let mut next = 0;
        for &start in offsets {
            if start < next {
                continue;
            }
            let Some(tail) = text.get(start..) else {
                continue;
            };
            let Some(label) = MEDIA.iter().find(|label| tail.starts_with(&label.fallback)) else {
                continue;
            };
            output.push_str(&text[next..start]);
            output.push_str(&label.english);
            next = start + label.fallback.len();
        }
        if next == 0 {
            return Cow::Borrowed(text);
        }
        output.push_str(&text[next..]);
        return Cow::Owned(output);
    }
    // Live and older assistant streams carry Markdown only. Recognize the
    // exact media markers, including the surrounding image paragraph breaks.
    let mut result = Cow::Borrowed(text);
    for label in MEDIA.iter() {
        if result.contains(&label.fallback) {
            result = Cow::Owned(result.replace(&label.fallback, &label.english));
        }
    }
    result
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_generated_media_in_prompts_is_translated() {
        let marker = &MEDIA[1].fallback;
        let prompt = format!("quote {marker} then {marker}");
        let offset = prompt.len() - marker.len();
        assert_eq!(
            localize_media(&prompt, Some(&[offset])),
            format!("quote {marker} then [Audio · MP3]")
        );
        assert_eq!(localize_media(&prompt, Some(&[usize::MAX])), prompt);
        let image = format!("before{}after", MEDIA[0].fallback);
        assert_eq!(
            localize_media(&image, None),
            format!("before{}after", MEDIA[0].english)
        );
    }
}
