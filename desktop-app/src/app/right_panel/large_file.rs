use std::collections::HashMap;
use std::ops::Range;
use std::sync::Arc;

use gpui::{AnyElement, Hsla, SharedString, TextRun, div, font, prelude::*, px};
use parking_lot::Mutex;

use crate::md::highlight::{self, Carry, Lang, Token, TokenClass};
use crate::md::render::{self as md_render, FlatText, Palette as MarkdownPalette, TranscriptSelection};
use crate::md::selection::TextKey;
use crate::theme::Theme;

/// Maximum byte size that stays on the editable `TextInput` path.
pub(super) const EDITABLE_MAX_BYTES: usize = 512 * 1024;
/// Maximum logical line count that stays on the editable `TextInput` path.
pub(super) const EDITABLE_MAX_LINES: usize = 10_000;
/// Maximum byte length of a single physical line that stays on the editable `TextInput` path.
pub(super) const EDITABLE_MAX_LINE_BYTES: usize = 4_096;

/// Files up to this size are transferred in full and shown in the virtualized
/// read-only viewer. Larger files transfer only `TRUNCATED_PREVIEW_BYTES`.
pub(super) const FULL_PREVIEW_MAX_BYTES: usize = 4 * 1024 * 1024;
/// UTF-8 prefix byte cap transferred when a file exceeds `FULL_PREVIEW_MAX_BYTES`.
pub(super) const TRUNCATED_PREVIEW_BYTES: usize = 1024 * 1024;

/// Maximum Markdown file size rendered through the rich Markdown previewer.
pub(super) const MARKDOWN_PREVIEW_MAX_BYTES: usize = 512 * 1024;
/// Maximum HTML file size loaded into the sandboxed WebView previewer.
pub(super) const PUBLISHED_HTML_MAX_BYTES: usize = 2 * 1024 * 1024;

/// Maximum text size for viewport syntax highlighting in the virtualized viewer.
pub(super) const HIGHLIGHT_MAX_BYTES: usize = 1024 * 1024;
/// Maximum bytes placed into a single display row so no individual `StyledText`
/// ever shapes an oversized single-line payload (e.g. minified JSON/JS).
pub(super) const CHUNK_MAX_BYTES: usize = 2_048;

const HIGHLIGHT_CHECKPOINT_STRIDE: usize = 256;
const TOKEN_CACHE_CAP: usize = 2_048;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum LargeFileReason {
    /// File exceeded `FULL_PREVIEW_MAX_BYTES`; only a prefix was read.
    Truncated,
    /// File exceeded `EDITABLE_MAX_BYTES`.
    LargeSize,
    /// File exceeded `EDITABLE_MAX_LINES`.
    ManyLines,
    /// File contains at least one physical line longer than `EDITABLE_MAX_LINE_BYTES`.
    LongLine,
    /// Read-only published snapshot or source view that always uses the virtualized viewer.
    ReadOnlySource,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub(super) struct DisplayRow {
    /// 1-based physical line number on the first chunk of a line, `None` on continuation chunks.
    pub line_number: Option<usize>,
    /// 0-based physical line index into `LargeFileSnapshot::physical_lines`.
    pub physical_line: usize,
    /// Exact byte range in `LargeFileSnapshot::content`.
    pub byte_range: Range<usize>,
    /// True for continuation rows produced by splitting an ultra-long physical line.
    pub is_continuation: bool,
}

pub(in crate::app) struct LargeFileSnapshot {
    pub(in crate::app) content: Arc<str>,
    pub(super) rows: Vec<DisplayRow>,
    physical_lines: Vec<Range<usize>>,
    pub(super) line_count: usize,
    pub(super) total_bytes: u64,
    pub(in crate::app) truncated: bool,
    pub(super) has_long_lines: bool,
    pub(super) highlight_enabled: bool,
    pub(super) language: Option<Lang>,
    pub(super) reason: LargeFileReason,
    carry_checkpoints: Vec<Carry>,
    token_cache: Mutex<HashMap<usize, Arc<[Token]>>>,
}

/// Decides whether `content` should bypass `TextInput` and render in the
/// virtualized read-only viewer instead.
pub(super) fn classify_text_file(content: &str, truncated: bool) -> Option<LargeFileReason> {
    if truncated {
        return Some(LargeFileReason::Truncated);
    }
    if content.len() > EDITABLE_MAX_BYTES {
        return Some(LargeFileReason::LargeSize);
    }
    let mut line_count = 0usize;
    let mut has_long_line = false;
    for raw_line in content.as_bytes().split(|&byte| byte == b'\n') {
        line_count += 1;
        let line_len = raw_line
            .strip_suffix(b"\r")
            .map_or(raw_line.len(), |trimmed| trimmed.len());
        if line_len > EDITABLE_MAX_LINE_BYTES {
            has_long_line = true;
            break;
        }
        if line_count > EDITABLE_MAX_LINES {
            return Some(LargeFileReason::ManyLines);
        }
    }
    if has_long_line {
        return Some(LargeFileReason::LongLine);
    }
    None
}

/// Formats a byte count into a compact human-readable label (e.g. `12.4 MB`).
pub(super) fn format_byte_size(bytes: u64) -> String {
    const KIB: f64 = 1024.0;
    const MIB: f64 = 1024.0 * 1024.0;
    const GIB: f64 = 1024.0 * 1024.0 * 1024.0;

    let value = bytes as f64;
    if value >= GIB {
        format!("{:.1} GB", value / GIB)
    } else if value >= MIB {
        format!("{:.1} MB", value / MIB)
    } else if value >= KIB {
        format!("{:.1} KB", value / KIB)
    } else {
        format!("{bytes} B")
    }
}

/// Splits `slice` (anchored at `base_offset`) into UTF-8-safe byte ranges no
/// larger than `max_bytes`.
fn chunk_line_ranges(slice: &str, base_offset: usize, max_bytes: usize) -> Vec<Range<usize>> {
    if slice.len() <= max_bytes {
        return vec![base_offset..base_offset + slice.len()];
    }
    let mut chunks = Vec::with_capacity(slice.len().div_ceil(max_bytes));
    let mut start = 0usize;
    while start < slice.len() {
        let mut end = (start + max_bytes).min(slice.len());
        while end > start && !slice.is_char_boundary(end) {
            end -= 1;
        }
        if end == start {
            // Single codepoint wider than `max_bytes` (only possible in tests with tiny caps).
            end = slice[start..]
                .chars()
                .next()
                .map_or(slice.len(), |ch| start + ch.len_utf8());
        }
        chunks.push(base_offset + start..base_offset + end);
        start = end;
    }
    chunks
}

impl LargeFileSnapshot {
    /// Builds a virtualized line/chunk index and syntax carry checkpoints.
    /// Designed to run on a background worker thread so opening a multi-megabyte
    /// file does zero parsing or tokenization on the UI thread.
    pub(super) fn from_text(
        content: String,
        total_bytes: u64,
        truncated: bool,
        language: Option<Lang>,
        reason: LargeFileReason,
    ) -> Self {
        let content: Arc<str> = Arc::from(content);
        let bytes = content.as_bytes();
        let mut physical_lines = Vec::new();
        let mut rows = Vec::new();
        let mut has_long_lines = false;

        let mut offset = 0usize;
        let mut line_ix = 0usize;
        for raw_line in bytes.split(|&byte| byte == b'\n') {
            let trimmed_len = raw_line
                .strip_suffix(b"\r")
                .map_or(raw_line.len(), |trimmed| trimmed.len());
            let line_start = offset;
            let line_end = offset + trimmed_len;
            physical_lines.push(line_start..line_end);

            let line_str = &content[line_start..line_end];
            if line_str.len() > CHUNK_MAX_BYTES {
                has_long_lines = true;
                for (chunk_ix, chunk_range) in
                    chunk_line_ranges(line_str, line_start, CHUNK_MAX_BYTES)
                        .into_iter()
                        .enumerate()
                {
                    rows.push(DisplayRow {
                        line_number: (chunk_ix == 0).then_some(line_ix + 1),
                        physical_line: line_ix,
                        byte_range: chunk_range,
                        is_continuation: chunk_ix > 0,
                    });
                }
            } else {
                rows.push(DisplayRow {
                    line_number: Some(line_ix + 1),
                    physical_line: line_ix,
                    byte_range: line_start..line_end,
                    is_continuation: false,
                });
            }

            offset += raw_line.len() + 1;
            line_ix += 1;
        }

        if rows.is_empty() {
            physical_lines.push(0..0);
            rows.push(DisplayRow {
                line_number: Some(1),
                physical_line: 0,
                byte_range: 0..0,
                is_continuation: false,
            });
        }

        let line_count = physical_lines.len();
        let highlight_enabled =
            language.is_some() && content.len() <= HIGHLIGHT_MAX_BYTES && !has_long_lines;
        let mut carry_checkpoints = Vec::new();
        if highlight_enabled && let Some(lang) = language {
            let checkpoint_count = line_count.div_ceil(HIGHLIGHT_CHECKPOINT_STRIDE);
            carry_checkpoints.reserve(checkpoint_count);
            let mut carry = Carry::None;
            for (idx, range) in physical_lines.iter().enumerate() {
                if idx % HIGHLIGHT_CHECKPOINT_STRIDE == 0 {
                    carry_checkpoints.push(carry);
                }
                let (_, next) = highlight::tokenize_line(lang, &content[range.clone()], carry);
                carry = next;
            }
        }

        Self {
            content,
            rows,
            physical_lines,
            line_count,
            total_bytes,
            truncated,
            has_long_lines,
            highlight_enabled,
            language,
            reason,
            carry_checkpoints,
            token_cache: Mutex::new(HashMap::new()),
        }
    }

    /// Maps a byte offset inside `content` to the display row containing it.
    pub(in crate::app) fn row_for_byte_offset(&self, offset: usize) -> usize {
        if self.rows.is_empty() {
            return 0;
        }
        let idx = self
            .rows
            .partition_point(|row| row.byte_range.end <= offset);
        idx.min(self.rows.len() - 1)
    }

    /// Lazily tokenizes the 256-line stride containing `physical_line` and caches
    /// the result so scrolling only pays for visible lines.
    fn tokens_for_line(&self, physical_line: usize) -> Option<Arc<[Token]>> {
        if !self.highlight_enabled {
            return None;
        }
        let lang = self.language?;
        {
            let cache = self.token_cache.lock();
            if let Some(tokens) = cache.get(&physical_line) {
                return Some(tokens.clone());
            }
        }

        let checkpoint_ix = physical_line / HIGHLIGHT_CHECKPOINT_STRIDE;
        let start_line = checkpoint_ix * HIGHLIGHT_CHECKPOINT_STRIDE;
        let end_line = (start_line + HIGHLIGHT_CHECKPOINT_STRIDE).min(self.physical_lines.len());
        let mut carry = self
            .carry_checkpoints
            .get(checkpoint_ix)
            .copied()
            .unwrap_or(Carry::None);
        let mut block = Vec::with_capacity(end_line.saturating_sub(start_line));
        for line_ix in start_line..end_line {
            let line = &self.content[self.physical_lines[line_ix].clone()];
            let (tokens, next) = highlight::tokenize_line(lang, line, carry);
            carry = next;
            block.push((line_ix, Arc::<[Token]>::from(tokens)));
        }

        let mut target = None;
        let mut cache = self.token_cache.lock();
        if cache.len() + block.len() > TOKEN_CACHE_CAP {
            cache.clear();
        }
        for (line_ix, tokens) in block {
            if line_ix == physical_line {
                target = Some(tokens.clone());
            }
            cache.insert(line_ix, tokens);
        }
        target
    }

    pub(super) fn flat_text_for_row(
        &self,
        row_ix: usize,
        theme: &Theme,
        search_matches: &[Range<usize>],
        active_match: Option<&Range<usize>>,
    ) -> FlatText {
        let Some(row) = self.rows.get(row_ix) else {
            return FlatText {
                text: SharedString::default(),
                runs: Vec::new(),
                links: Vec::new(),
                code_ranges: Vec::new(),
                math: None,
            };
        };
        let row_text = &self.content[row.byte_range.clone()];
        let row_len = row_text.len();
        if row_len == 0 {
            return FlatText {
                text: SharedString::default(),
                runs: Vec::new(),
                links: Vec::new(),
                code_ranges: Vec::new(),
                math: None,
            };
        }

        let tokens = self.tokens_for_line(row.physical_line);
        let line_start = self.physical_lines[row.physical_line].start;
        let local_offset = row.byte_range.start - line_start;

        // Gather only search matches overlapping this single display row via binary search.
        let mut local_matches: Vec<Range<usize>> = Vec::new();
        if !search_matches.is_empty() {
            let first = search_matches.partition_point(|found| found.end <= row.byte_range.start);
            for found in &search_matches[first..] {
                if found.start >= row.byte_range.end {
                    break;
                }
                let start = found.start.max(row.byte_range.start) - row.byte_range.start;
                let end = found.end.min(row.byte_range.end) - row.byte_range.start;
                if start < end {
                    local_matches.push(start..end);
                }
            }
        }
        let local_active = active_match.and_then(|found| {
            if found.end <= row.byte_range.start || found.start >= row.byte_range.end {
                return None;
            }
            let start = found.start.max(row.byte_range.start) - row.byte_range.start;
            let end = found.end.min(row.byte_range.end) - row.byte_range.start;
            (start < end).then_some(start..end)
        });

        let palette = MarkdownPalette::from_theme(theme);
        let code_font = font(md_render::MONO_FAMILY);
        let match_wash = theme.warning.opacity(0.24);
        let active_wash = theme.warning.opacity(0.52);

        let runs = if tokens.is_none() && local_matches.is_empty() && local_active.is_none() {
            vec![TextRun {
                len: row_len,
                font: code_font,
                color: theme.text,
                background_color: None,
                underline: None,
                strikethrough: None,
            }]
        } else {
            // Map line-relative tokens into row-relative spans.
            let mut local_tokens: Vec<(Range<usize>, TokenClass)> = Vec::new();
            if let Some(tokens) = tokens.as_ref() {
                for token in tokens.iter() {
                    if token.range.end <= local_offset {
                        continue;
                    }
                    if token.range.start >= local_offset + row_len {
                        break;
                    }
                    let start = token.range.start.saturating_sub(local_offset);
                    let end = (token.range.end - local_offset).min(row_len);
                    if start < end {
                        local_tokens.push((start..end, token.class));
                    }
                }
            }

            let mut boundaries = Vec::with_capacity(
                2 + local_tokens.len() * 2 + local_matches.len() * 2 + usize::from(local_active.is_some()) * 2,
            );
            boundaries.push(0);
            boundaries.push(row_len);
            for (range, _) in &local_tokens {
                boundaries.push(range.start);
                boundaries.push(range.end);
            }
            for range in &local_matches {
                boundaries.push(range.start);
                boundaries.push(range.end);
            }
            if let Some(active) = &local_active {
                boundaries.push(active.start);
                boundaries.push(active.end);
            }
            boundaries.sort_unstable();
            boundaries.dedup();

            let mut out = Vec::with_capacity(boundaries.len().saturating_sub(1));
            for pair in boundaries.windows(2) {
                let start = pair[0];
                let end = pair[1];
                if start >= end {
                    continue;
                }
                let token_idx = local_tokens.partition_point(|(range, _)| range.end <= start);
                let color: Hsla = local_tokens
                    .get(token_idx)
                    .filter(|(range, _)| range.start <= start && range.end >= end)
                    .map_or(theme.text, |(_, class)| palette.token(*class));
                let background_color = if local_active
                    .as_ref()
                    .is_some_and(|range| range.start <= start && range.end >= end)
                {
                    Some(active_wash)
                } else {
                    let match_idx = local_matches.partition_point(|range| range.end <= start);
                    local_matches
                        .get(match_idx)
                        .is_some_and(|range| range.start <= start && range.end >= end)
                        .then_some(match_wash)
                };
                out.push(TextRun {
                    len: end - start,
                    font: code_font.clone(),
                    color,
                    background_color,
                    underline: None,
                    strikethrough: None,
                });
            }
            out
        };

        FlatText {
            text: SharedString::from(row_text.to_owned()),
            runs,
            links: Vec::new(),
            code_ranges: Vec::new(),
            math: None,
        }
    }
}

/// Renders one virtualized row of a `LargeFileSnapshot` with a line-number
/// gutter and soft-wrapping selectable text.
#[allow(clippy::too_many_arguments)]
pub(super) fn render_large_file_row(
    snapshot: &LargeFileSnapshot,
    row_ix: usize,
    key_prefix: &str,
    gutter_width: f32,
    text_size: f32,
    line_height: f32,
    selection: &TranscriptSelection,
    search_matches: &[Range<usize>],
    active_match: Option<&Range<usize>>,
    theme: &Theme,
) -> AnyElement {
    let Some(row) = snapshot.rows.get(row_ix) else {
        return div().h(px(line_height)).into_any_element();
    };
    let flat = snapshot.flat_text_for_row(row_ix, theme, search_matches, active_match);
    let selectable = md_render::selectable_flat_text(
        &flat,
        TextKey::new(format!("{key_prefix}-row"), row_ix),
        selection.clone(),
        theme.code_wash,
        theme.selection,
        // Continuation chunks belong to the same physical line; joining them
        // with a line break on copy would corrupt minified lines, while
        // distinct physical lines copy separated by newlines.
        false,
    );
    let gutter_label = match row.line_number {
        Some(number) => number.to_string(),
        None if row.is_continuation => "↪".to_owned(),
        None => String::new(),
    };
    let gutter = div()
        .w(px(gutter_width))
        .min_h(px(line_height))
        .self_stretch()
        .flex_none()
        .pr(px(10.0))
        .flex()
        .items_start()
        .justify_end()
        .text_color(theme.text_ghost)
        .child(gutter_label);

    div()
        .id(SharedString::from(format!("{key_prefix}-row-{row_ix}")))
        .w_full()
        .min_w_0()
        .min_h(px(line_height))
        .flex_none()
        .flex()
        .items_stretch()
        .font_family(md_render::MONO_FAMILY)
        .text_size(px(text_size))
        .line_height(px(line_height))
        .child(gutter)
        .child(
            div()
                .min_h(px(line_height))
                .min_w_0()
                .flex_1()
                .pr(px(10.0))
                .overflow_hidden()
                .whitespace_normal()
                .child(selectable),
        )
        .into_any_element()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn classify_text_file_distinguishes_editable_and_large_cases() {
        assert_eq!(classify_text_file("fn main() {}\n", false), None);
        assert_eq!(
            classify_text_file("short", true),
            Some(LargeFileReason::Truncated)
        );

        let oversized = "a\n".repeat((EDITABLE_MAX_BYTES / 2) + 10);
        assert_eq!(
            classify_text_file(&oversized, false),
            Some(LargeFileReason::LargeSize)
        );

        let many_lines = "\n".repeat(EDITABLE_MAX_LINES + 5);
        assert_eq!(
            classify_text_file(&many_lines, false),
            Some(LargeFileReason::ManyLines)
        );

        let long_line = "x".repeat(EDITABLE_MAX_LINE_BYTES + 1);
        assert_eq!(
            classify_text_file(&long_line, false),
            Some(LargeFileReason::LongLine)
        );
    }

    #[test]
    fn ultra_long_utf8_lines_split_cleanly_into_bounded_chunks() {
        let single_line = "汉字".repeat(1_000); // 6,000 bytes, 1 physical line
        let snapshot = LargeFileSnapshot::from_text(
            single_line.clone(),
            single_line.len() as u64,
            false,
            Some(Lang::Json),
            LargeFileReason::LongLine,
        );

        assert_eq!(snapshot.line_count, 1);
        assert!(snapshot.has_long_lines);
        assert!(!snapshot.highlight_enabled);
        assert_eq!(snapshot.rows.len(), 3);
        assert_eq!(snapshot.rows[0].line_number, Some(1));
        assert!(!snapshot.rows[0].is_continuation);
        assert_eq!(snapshot.rows[1].line_number, None);
        assert!(snapshot.rows[1].is_continuation);

        let mut reconstructed = String::new();
        for row in &snapshot.rows {
            assert!(row.byte_range.len() <= CHUNK_MAX_BYTES);
            reconstructed.push_str(&snapshot.content[row.byte_range.clone()]);
        }
        assert_eq!(reconstructed, single_line);

        // Byte-offset lookup maps into the exact continuation chunk.
        let mid_offset = snapshot.rows[1].byte_range.start + 6;
        assert_eq!(snapshot.row_for_byte_offset(mid_offset), 1);
    }

    #[test]
    fn viewport_highlight_checkpoints_preserve_multiline_block_comments() {
        // Put a block comment starting before checkpoint 0 and closing well after line 256.
        let mut lines = Vec::new();
        lines.push("/* start block comment".to_owned());
        for i in 1..300 {
            lines.push(format!("still inside comment line {i}"));
        }
        lines.push("end comment */".to_owned());
        lines.push("let x = 42;".to_owned());
        let text = lines.join("\n");

        let snapshot = LargeFileSnapshot::from_text(
            text.clone(),
            text.len() as u64,
            false,
            Some(Lang::Rust),
            LargeFileReason::ReadOnlySource,
        );
        assert!(snapshot.highlight_enabled);
        assert!(snapshot.carry_checkpoints.len() >= 2);

        // Line 280 is past the first 256-line checkpoint and must still tokenize as Comment.
        let comment_tokens = snapshot.tokens_for_line(280).expect("highlighted");
        assert_eq!(comment_tokens.len(), 1);
        assert_eq!(comment_tokens[0].class, TokenClass::Comment);

        // Line 301 is after the closing `*/` and must tokenize Rust keywords/numbers.
        let code_tokens = snapshot.tokens_for_line(301).expect("highlighted");
        assert!(code_tokens.iter().any(|t| t.class == TokenClass::Keyword));
        assert!(code_tokens.iter().any(|t| t.class == TokenClass::Number));
    }

    #[test]
    fn format_byte_size_formats_human_readable_units() {
        assert_eq!(format_byte_size(512), "512 B");
        assert_eq!(format_byte_size(1536), "1.5 KB");
        assert_eq!(format_byte_size(5 * 1024 * 1024), "5.0 MB");
    }
}
