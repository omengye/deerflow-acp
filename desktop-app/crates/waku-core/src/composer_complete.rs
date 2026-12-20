//! Daemon-side workspace discovery. Only the cached results are used during rendering.

use std::collections::BTreeSet;
use std::path::Path;

use crate::model::ProviderKind;
use waku_shared::composer_complete::sort_commands_for_display;
pub use waku_shared::composer_complete::{
    CommandScope, FILE_INDEX_CAP, FILTER_CAP, FileEntry, Scored, SlashCommand, Trigger, TriggerKind,
    detect_trigger, expand_command_template, filter_commands, filter_files, highlight_byte_ranges,
    matcher, merge_reported_commands, resolved_submission,
};

const COMMAND_SCAN_CAP: usize = 500;
const COMMAND_FILE_MAX_BYTES: u64 = 64 * 1024;
const WALK_MAX_DEPTH: usize = 8;

// ── Slash commands ─────────────────────────────────────────────────────────

/// Discover shared skills and user-defined commands for the current workspace.
pub fn discover_slash_commands(
    provider: ProviderKind,
    project_root: &Path,
    _binary_override: Option<&str>,
) -> Vec<SlashCommand> {
    if !provider.is_available() {
        return Vec::new();
    }
    assemble_slash_commands(project_root)
}

fn assemble_slash_commands(project_root: &Path) -> Vec<SlashCommand> {
    let home = dirs::home_dir();
    let mut commands = Vec::new();
    scan_skill_files(
        &project_root.join(".agents/skills"),
        &mut commands,
    );
    if let Some(home) = home.as_deref() {
        scan_skill_files(&home.join(".agents/skills"), &mut commands);
    }
    scan_command_files(
        &project_root.join(".waku/commands"),
        CommandScope::Project,
        true,
        &mut commands,
    );
    if let Some(home) = home.as_deref() {
        scan_command_files(
            &home.join(".config/waku/commands"),
            CommandScope::User,
            true,
            &mut commands,
        );
    }
    let mut commands = dedup_and_sort_commands(commands);
    // `/resume` belongs to Waku rather than any one provider. Reserve the
    // name after provider/project discovery so every composer exposes the
    // same picker and submitting it can never leak into an agent turn.
    commands.retain(|command| command.name != "resume");
    commands.push(SlashCommand {
        name: "resume".to_owned(),
        description: crate::i18n::translate("commands.resume_description"),
        scope: CommandScope::Waku,
        argument_hint: None,
        template: None,
    });
    sort_commands_for_display(&mut commands);
    commands
}

/// Most-specific scope wins on a name collision, matching how the CLIs resolve
/// their own lookups. Once collisions are resolved, the picker puts built-ins
/// first and skills last; within each scope the list reads alphabetically.
fn dedup_and_sort_commands(mut commands: Vec<SlashCommand>) -> Vec<SlashCommand> {
    // `CommandScope`'s declaration order describes resolution precedence,
    // which intentionally differs from the picker's presentation order.
    commands.sort_by(|a, b| (a.scope, &a.name).cmp(&(b.scope, &b.name)));
    let mut seen = BTreeSet::new();
    commands.retain(|command| seen.insert(command.name.clone()));
    sort_commands_for_display(&mut commands);
    commands
}

/// Collect `*.md` command files under `root`, one command per file, with
/// subdirectories namespacing the name (`a/b.md` → `a:b`).
fn scan_command_files(
    root: &Path,
    scope: CommandScope,
    expand: bool,
    commands: &mut Vec<SlashCommand>,
) {
    let mut stack = vec![(root.to_path_buf(), Vec::<String>::new())];
    while let Some((dir, namespace)) = stack.pop() {
        if namespace.len() > 3 || commands.len() >= COMMAND_SCAN_CAP {
            continue;
        }
        let Ok(entries) = std::fs::read_dir(&dir) else {
            continue;
        };
        for entry in entries.flatten() {
            if commands.len() >= COMMAND_SCAN_CAP {
                return;
            }
            let path = entry.path();
            let Some(name) = path.file_name().and_then(|name| name.to_str()) else {
                continue;
            };
            if name.starts_with('.') {
                continue;
            }
            // `Path::is_dir` and `fs::metadata` follow symlinks, which
            // `DirEntry::file_type` does not — command and skill trees are
            // routinely symlinked out of dotfile repos.
            if path.is_dir() {
                let mut namespace = namespace.clone();
                namespace.push(name.to_owned());
                stack.push((path, namespace));
                continue;
            }
            let Some(stem) = name.strip_suffix(".md") else {
                continue;
            };
            if std::fs::metadata(&path).is_ok_and(|meta| meta.len() > COMMAND_FILE_MAX_BYTES) {
                continue;
            }
            let Ok(contents) = std::fs::read_to_string(&path) else {
                continue;
            };
            let front = parse_frontmatter(&contents);
            let name = namespace
                .iter()
                .map(String::as_str)
                .chain([stem])
                .collect::<Vec<_>>()
                .join(":");
            commands.push(SlashCommand {
                name,
                description: front
                    .description
                    .unwrap_or_else(|| first_line_summary(front.body)),
                scope,
                argument_hint: front.argument_hint,
                template: expand.then(|| front.body.trim().to_owned()),
            });
        }
    }
}

/// Collect skills — one directory per skill with a `SKILL.md` — as provider
/// commands. Always passthrough: the provider-native invocation goes through
/// verbatim, and its own skill machinery resolves it.
fn scan_skill_files( root: &Path, commands: &mut Vec<SlashCommand>) {
    let Ok(entries) = std::fs::read_dir(root) else {
        return;
    };
    for entry in entries.flatten() {
        if commands.len() >= COMMAND_SCAN_CAP {
            return;
        }
        // Follows symlinks — skills are routinely linked into place.
        if !entry.path().is_dir() {
            continue;
        }
        let Some(dir_name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if dir_name.starts_with('.') {
            continue;
        }
        let Ok(contents) = std::fs::read_to_string(entry.path().join("SKILL.md")) else {
            continue;
        };
        let front = parse_frontmatter(&contents);
        let name = front.name.unwrap_or(dir_name);
        commands.push(SlashCommand {
            name,
            description: front.description.unwrap_or_default(),
            scope: CommandScope::Skill,
            argument_hint: None,
            template: None,
        });
    }
}

struct Frontmatter<'a> {
    name: Option<String>,
    description: Option<String>,
    argument_hint: Option<String>,
    body: &'a str,
}

/// Pull the few keys the picker shows out of a leading YAML block. The shared
/// frontmatter reader understands simple scalar values and block strings, and
/// skips unsupported lines so an extra key never costs the command its listing.
fn parse_frontmatter(contents: &str) -> Frontmatter<'_> {
    let mut front = Frontmatter {
        name: None,
        description: None,
        argument_hint: None,
        body: contents,
    };
    front.body = crate::frontmatter::parse_frontmatter_fields(contents, |key, value| match key {
        "name" => front.name = Some(value),
        "description" => front.description = Some(value),
        "argument-hint" => front.argument_hint = Some(value),
        _ => {}
    });
    front
}

/// A command file with no description still deserves a one-line gloss: its
/// opening prose, clipped to a row's worth.
fn first_line_summary(body: &str) -> String {
    let line = body
        .lines()
        .map(str::trim)
        .find(|line| !line.is_empty() && !line.starts_with('#'))
        .unwrap_or_default();
    let mut summary = String::with_capacity(line.len().min(100));
    for (count, character) in line.chars().enumerate() {
        if count >= 100 {
            summary.push('…');
            break;
        }
        summary.push(character);
    }
    summary
}

// ── Workspace file index ───────────────────────────────────────────────────

/// Index the project's files for `@` mentions. Background executor only.
///
/// `git ls-files` — tracked plus unignored untracked — is the authoritative
/// listing for a repository and costs one subprocess for the whole tree. A
/// plain directory gets a bounded walk instead.
pub fn list_project_files(root: &Path, cap: usize) -> Vec<FileEntry> {
    let files = git_listed_files(root, cap).unwrap_or_else(|| walked_files(root, cap));
    let mut directories = BTreeSet::new();
    for file in &files {
        let mut path = file.as_str();
        while let Some(index) = path.rfind('/') {
            path = &path[..index];
            if !directories.insert(path) {
                break;
            }
        }
    }
    let mut entries = directories
        .into_iter()
        .map(|directory| FileEntry {
            path: format!("{directory}/"),
            is_dir: true,
        })
        .chain(files.iter().map(|file| FileEntry {
            path: file.clone(),
            is_dir: false,
        }))
        .collect::<Vec<_>>();
    // Shallow entries first, so an empty query opens on the project's own
    // top level rather than deep generated paths.
    entries.sort_by(|a, b| {
        let depth = |entry: &FileEntry| entry.path.matches('/').count() - usize::from(entry.is_dir);
        (depth(a), &a.path).cmp(&(depth(b), &b.path))
    });
    entries.truncate(cap);
    entries
}

fn git_listed_files(root: &Path, cap: usize) -> Option<Vec<String>> {
    let output = crate::command_env::plain_command("git")
        .arg("-C")
        .arg(root)
        .args([
            "ls-files",
            "--cached",
            "--others",
            "--exclude-standard",
            "-z",
        ])
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let listing = String::from_utf8(output.stdout).ok()?;
    Some(
        listing
            .split('\0')
            .filter(|path| !path.is_empty())
            .take(cap)
            .map(str::to_owned)
            .collect(),
    )
}

/// Directories a non-git walk never descends into: dependency and build output
/// trees drown the useful paths and can be arbitrarily large.
const WALK_SKIP: [&str; 7] = [
    "node_modules",
    "target",
    "dist",
    "build",
    "out",
    "vendor",
    "__pycache__",
];

fn walked_files(root: &Path, cap: usize) -> Vec<String> {
    let mut files = Vec::new();
    let mut stack = vec![(root.to_path_buf(), String::new(), 0usize)];
    while let Some((dir, prefix, depth)) = stack.pop() {
        if depth > WALK_MAX_DEPTH || files.len() >= cap {
            continue;
        }
        let Ok(entries) = std::fs::read_dir(&dir) else {
            continue;
        };
        for entry in entries.flatten() {
            if files.len() >= cap {
                break;
            }
            let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
                continue;
            };
            if name.starts_with('.') || WALK_SKIP.contains(&name.as_str()) {
                continue;
            }
            let relative = if prefix.is_empty() {
                name.clone()
            } else {
                format!("{prefix}/{name}")
            };
            // `fs::metadata` follows symlinks; the depth cap bounds any
            // symlink cycle a walk could wander into.
            match std::fs::metadata(entry.path()) {
                Ok(meta) if meta.is_dir() => stack.push((entry.path(), relative, depth + 1)),
                Ok(meta) if meta.is_file() => files.push(relative),
                _ => {}
            }
        }
    }
    files
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::ReportedCommand;
    use std::ops::Range;

    #[test]
    fn slash_triggers_only_as_the_first_token_of_a_line() {
        let trigger = detect_trigger("/com", 4).expect("slash at start triggers");
        assert_eq!(trigger.kind, TriggerKind::Command);
        assert_eq!(trigger.query, "com");
        assert_eq!(trigger.range, 0..4);

        assert!(detect_trigger("fix this /now", 13).is_none());
        assert!(detect_trigger("/compact the log", 16).is_none());
        // Mid-token cursor completes the typed half only.
        assert_eq!(detect_trigger("/compact", 4).unwrap().query, "com");
        // A slash on a later line is still a command position.
        let trigger = detect_trigger("first\n/rev", 10).expect("line start triggers");
        assert_eq!(trigger.range, 6..10);
    }

    #[test]
    fn at_triggers_on_token_start_only() {
        let trigger = detect_trigger("see @src/ap", 11).expect("token-start @ triggers");
        assert_eq!(trigger.kind, TriggerKind::File);
        assert_eq!(trigger.query, "src/ap");
        assert_eq!(trigger.range, 4..11);

        let trigger = detect_trigger("@", 1).expect("bare @ triggers");
        assert_eq!(trigger.query, "");
        assert!(detect_trigger("mail user@host", 14).is_none());
        assert!(detect_trigger("see @src done", 13).is_none());
        // Cursor before the sigil is not inside the token.
        assert!(detect_trigger("@src", 0).is_none());
    }

    #[test]
    fn frontmatter_yields_metadata_and_body() {
        let front = parse_frontmatter(
            "---\ndescription: \"Run the review\"\nargument-hint: [pr-number]\n---\nReview PR $1.",
        );
        assert_eq!(front.description.as_deref(), Some("Run the review"));
        assert_eq!(front.argument_hint.as_deref(), Some("[pr-number]"));
        assert_eq!(front.body, "Review PR $1.");

        let folded = parse_frontmatter(
            "---\ndescription: >-\n  Run the review\n  across changed files.\nargument-hint: [pr-number]\n---\nReview PR $1.",
        );
        assert_eq!(
            folded.description.as_deref(),
            Some("Run the review across changed files.")
        );
        assert_eq!(folded.argument_hint.as_deref(), Some("[pr-number]"));

        let indented = parse_frontmatter(
            "---\ndescription: >-\n  Run:\n    cargo test\n  before merging.\n---\nBody",
        );
        assert_eq!(
            indented.description.as_deref(),
            Some("Run:\n  cargo test\nbefore merging.")
        );

        let plain = parse_frontmatter("Just a prompt body.");
        assert!(plain.description.is_none());
        assert_eq!(plain.body, "Just a prompt body.");
        assert_eq!(
            first_line_summary("# Title\n\nThe real summary."),
            "The real summary."
        );
    }

    #[test]
    fn templates_substitute_positionals_and_arguments() {
        assert_eq!(
            expand_command_template("Review $1 against $2.", "src/a.rs main"),
            "Review src/a.rs against main."
        );
        assert_eq!(
            expand_command_template("Fix: $ARGUMENTS", "the login bug"),
            "Fix: the login bug"
        );
        // Pi templates spell the same thing `$@`.
        assert_eq!(
            expand_command_template("Fix: $@", "the bug"),
            "Fix: the bug"
        );
        // No placeholders: the arguments still arrive, appended.
        assert_eq!(
            expand_command_template("Run the linter.", "src only"),
            "Run the linter.\n\nsrc only"
        );
        // Every `$1`–`$9` is a placeholder — unfilled ones vanish, matching
        // the CLIs' own dialect — while non-positional dollar text survives.
        assert_eq!(
            expand_command_template("cost is $5 and $1", ""),
            "cost is  and "
        );
        assert_eq!(
            expand_command_template("literal $x or $0", ""),
            "literal $x or $0"
        );
    }

    #[test]
    fn submission_expands_template_commands_only() {
        let commands = vec![
            SlashCommand {
                name: "fix".into(),
                description: String::new(),
                scope: CommandScope::User,
                argument_hint: None,
                template: Some("Fix $ARGUMENTS carefully.".into()),
            },
            SlashCommand {
                name: "compact".into(),
                description: String::new(),
                scope: CommandScope::Builtin,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "mattpocock-skills:to-spec".into(),
                description: String::new(),
                scope: CommandScope::Skill,
                argument_hint: None,
                template: None,
            },
        ];
        assert_eq!(
            resolved_submission(ProviderKind::DeerFlow, "/fix the tests", &commands).as_deref(),
            Some("Fix the tests carefully.")
        );
        assert_eq!(
            resolved_submission(ProviderKind::DeerFlow, "/compact", &commands),
            None
        );
        assert_eq!(
            resolved_submission(ProviderKind::DeerFlow, "/unknown thing", &commands),
            None
        );
        assert_eq!(
            resolved_submission(ProviderKind::DeerFlow, "plain prompt", &commands),
            None
        );

    }

    #[test]
    fn reported_commands_join_without_displacing_discovered_metadata() {
        let discovered = vec![
            SlashCommand {
                name: "compact".into(),
                description: "Free up context".into(),
                scope: CommandScope::Builtin,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "bare".into(),
                description: String::new(),
                scope: CommandScope::Project,
                argument_hint: None,
                template: Some("body".into()),
            },
        ];
        let reported = vec![
            ReportedCommand {
                name: "compact".into(),
                description: "Provider copy".into(),
            },
            ReportedCommand {
                name: "bare".into(),
                description: "Filled in".into(),
            },
            ReportedCommand {
                name: "statusline".into(),
                description: String::new(),
            },
        ];
        let merged = merge_reported_commands(&discovered, &reported);
        assert_eq!(merged.len(), 3);
        assert_eq!(
            merged
                .iter()
                .map(|command| command.name.as_str())
                .collect::<Vec<_>>(),
            ["compact", "statusline", "bare"]
        );
        // Discovered metadata wins; a report only fills gaps.
        let compact = merged.iter().find(|c| c.name == "compact").unwrap();
        assert_eq!(compact.description, "Free up context");
        let bare = merged.iter().find(|c| c.name == "bare").unwrap();
        assert_eq!(bare.description, "Filled in");
        assert!(bare.template.is_some(), "templates must survive the merge");
        assert!(merged.iter().any(|c| c.name == "statusline"));
    }

    #[test]
    fn name_collisions_resolve_to_the_most_specific_scope() {
        let commands = dedup_and_sort_commands(vec![
            SlashCommand {
                name: "deploy".into(),
                description: "user copy".into(),
                scope: CommandScope::User,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "deploy".into(),
                description: "project copy".into(),
                scope: CommandScope::Project,
                argument_hint: None,
                template: None,
            },
        ]);
        assert_eq!(commands.len(), 1);
        assert_eq!(commands[0].description, "project copy");
    }

    #[test]
    fn command_picker_puts_builtins_first_and_skills_last() {
        let commands = dedup_and_sort_commands(vec![
            SlashCommand {
                name: "deploy".into(),
                description: String::new(),
                scope: CommandScope::Skill,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "format".into(),
                description: String::new(),
                scope: CommandScope::User,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "lint".into(),
                description: String::new(),
                scope: CommandScope::Project,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "review".into(),
                description: String::new(),
                scope: CommandScope::Builtin,
                argument_hint: None,
                template: None,
            },
            SlashCommand {
                name: "commit".into(),
                description: String::new(),
                scope: CommandScope::Builtin,
                argument_hint: None,
                template: None,
            },
        ]);
        assert_eq!(
            commands
                .iter()
                .map(|command| (command.scope, command.name.as_str()))
                .collect::<Vec<_>>(),
            [
                (CommandScope::Builtin, "commit"),
                (CommandScope::Builtin, "review"),
                (CommandScope::Project, "lint"),
                (CommandScope::User, "format"),
                (CommandScope::Skill, "deploy"),
            ]
        );
    }

    #[test]
    fn file_filter_ranks_and_caps_matches() {
        let files = vec![
            FileEntry {
                path: "src/".into(),
                is_dir: true,
            },
            FileEntry {
                path: "src/app.rs".into(),
                is_dir: false,
            },
            FileEntry {
                path: "docs/appendix.md".into(),
                is_dir: false,
            },
            FileEntry {
                path: "README.md".into(),
                is_dir: false,
            },
        ];
        let mut matcher = matcher();
        let matched = filter_files(&files, "app", &mut matcher);
        let app = matched
            .iter()
            .find(|scored| scored.item.path == "src/app.rs")
            .expect("src/app.rs must match");
        // "app" matches contiguously at the basename: chars 4..7 of the path.
        assert_eq!(app.positions, vec![4, 5, 6]);
        assert!(matched.iter().all(|scored| scored.item.path != "README.md"));

        // Empty query keeps the given order, includes directories, and
        // carries no match positions to paint.
        let all = filter_files(&files, "", &mut matcher);
        assert_eq!(all[0].item.path, "src/");
        assert!(all[0].positions.is_empty());
        assert_eq!(all.len(), 4);
    }

    #[test]
    fn command_filter_matches_names() {
        let commands = vec![SlashCommand {
            name: "security-review".into(),
            description: "Review security".into(),
            scope: CommandScope::Builtin,
            argument_hint: None,
            template: None,
        }];
        let mut matcher = matcher();
        let matched = filter_commands(&commands, "sec", &mut matcher);
        assert_eq!(matched[0].item.name, "security-review");
        assert_eq!(matched[0].positions, vec![0, 1, 2]);
        assert_eq!(
            filter_commands(&commands, "", &mut matcher).len(),
            commands.len()
        );
    }

    #[test]
    fn highlight_ranges_merge_and_respect_segment_offsets() {
        // Positions over "src/app.rs": "a", "p", "p" at 4..7 and "r" at 8.
        let positions = vec![4, 5, 6, 8];
        // The basename segment starts at char 4.
        assert_eq!(
            highlight_byte_ranges("app.rs", &positions, 4),
            vec![0..3, 4..5]
        );
        // The directory segment sees none of them.
        assert_eq!(
            highlight_byte_ranges("src", &positions, 0),
            Vec::<Range<usize>>::new()
        );
        // Multi-byte characters produce byte-wide ranges.
        assert_eq!(highlight_byte_ranges("é.rs", &[0, 1], 0), vec![0..3]);
    }

    #[test]
    fn shared_skills_are_listed_raw_on_every_provider() {
        let root = std::env::temp_dir().join(format!("waku-skills-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        std::fs::create_dir_all(root.join(".agents/skills/deploy-runbook")).unwrap();
        std::fs::write(
            root.join(".agents/skills/deploy-runbook/SKILL.md"),
            "---\nname: deploy-runbook\ndescription: How we deploy\n---\nSteps…",
        )
        .unwrap();
        for provider in ProviderKind::ALL {
            let commands = assemble_slash_commands(&root);
            let skill = commands
                .iter()
                .find(|command| command.name == "deploy-runbook")
                .unwrap_or_else(|| panic!("{} misses the shared skill", provider.display_name()));
            assert_eq!(skill.scope, CommandScope::Skill);
            assert!(
                skill.template.is_none(),
                "skills are sent raw, never expanded"
            );
        }
        let commands = assemble_slash_commands(&root);
        assert!(resolved_submission(ProviderKind::DeerFlow, "/deploy-runbook staging", &commands).is_none());
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn waku_resume_is_reserved_and_listed_for_every_provider() {
        let root = std::env::temp_dir().join(format!("waku-resume-command-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        std::fs::create_dir_all(root.join(".waku/commands")).unwrap();
        std::fs::write(root.join(".waku/commands/resume.md"), "Project override").unwrap();

        for provider in ProviderKind::ALL {
            let commands = assemble_slash_commands(&root);
            let resume = commands
                .iter()
                .filter(|command| command.name == "resume")
                .collect::<Vec<_>>();
            assert_eq!(
                resume.len(),
                1,
                "{provider:?} has duplicate Resume commands",
            );
            assert_eq!(resume[0].scope, CommandScope::Waku);
            assert_eq!(resume[0].template, None);
            assert_eq!(
                resume[0].description,
                crate::i18n::translate("commands.resume_description")
            );
        }

        let _ = std::fs::remove_dir_all(&root);
    }

    // Windows gates symlink creation behind Developer Mode.
    #[cfg(unix)]
    #[test]
    fn symlinked_skills_and_command_dirs_are_discovered() {
        let root = std::env::temp_dir().join(format!("waku-symlink-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        // The real content lives outside the scanned roots, linked in — the
        // dotfile-repo layout that a `DirEntry::file_type` check misses.
        std::fs::create_dir_all(root.join("real/my-skill")).unwrap();
        std::fs::write(
            root.join("real/my-skill/SKILL.md"),
            "---\nname: my-skill\ndescription: linked skill\n---\nBody",
        )
        .unwrap();
        std::fs::create_dir_all(root.join("real/commands")).unwrap();
        std::fs::write(root.join("real/commands/deploy.md"), "Ship it.").unwrap();
        std::fs::create_dir_all(root.join("skills")).unwrap();
        std::os::unix::fs::symlink(root.join("real/my-skill"), root.join("skills/my-skill"))
            .unwrap();
        std::os::unix::fs::symlink(root.join("real/commands"), root.join("commands")).unwrap();

        let mut commands = Vec::new();
        scan_skill_files( &root.join("skills"), &mut commands);
        assert!(
            commands.iter().any(|c| c.name == "my-skill"),
            "symlinked skill missing: {commands:?}"
        );
        scan_command_files(
            &root.join("commands"),
            CommandScope::User,
            true,
            &mut commands,
        );
        assert!(
            commands.iter().any(|c| c.name == "deploy"),
            "commands under a symlinked root missing: {commands:?}"
        );
        let _ = std::fs::remove_dir_all(&root);
    }

    // Windows gates symlink creation behind Developer Mode.
    #[test]
    fn derived_directories_join_the_file_index() {
        let root = std::env::temp_dir().join(format!("waku-files-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        std::fs::create_dir_all(root.join("src/deep")).unwrap();
        std::fs::write(root.join("src/deep/lib.rs"), "x").unwrap();
        std::fs::write(root.join("main.rs"), "x").unwrap();
        let entries = list_project_files(&root, 100);
        let paths = entries
            .iter()
            .map(|entry| entry.path.as_str())
            .collect::<Vec<_>>();
        assert!(paths.contains(&"src/"), "derived dir missing: {paths:?}");
        assert!(paths.contains(&"src/deep/lib.rs"));
        // Shallow entries lead.
        assert_eq!(paths[0], "main.rs");
        assert!(
            paths.iter().position(|p| *p == "main.rs").unwrap()
                < paths.iter().position(|p| *p == "src/deep/lib.rs").unwrap()
        );
        let _ = std::fs::remove_dir_all(&root);
    }
}
