//! Run in a separate test process against the disposable native service fixture.
//! Paint production controls and dispatch keys through GPUI's test window.
use super::super::client::{TaskInfo, TeamCliClient};
use super::super::turn::Audience;
use super::*;
use std::time::{Duration, Instant};

struct Page {
    owner: Entity<Waku>,
    approval: Option<TaskInfo>,
    start: FocusHandle,
    frames: usize,
}

impl Render for Page {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        self.frames += 1;
        self.owner.update(cx, |app, cx| {
            let mut root = div()
                .relative()
                .size_full()
                .flex()
                .flex_col()
                .on_key_down(Waku::workspace_tab);
            if let Some(task) = self.approval.as_ref() {
                let theme = Theme::current(cx);
                root = root
                    .child(div().id("before-approval").track_focus(&self.start))
                    .children(app.render_approval_banners(task, &theme, false, cx));
            } else {
                root = root.child(app.render_team_workspace(window, cx));
            }
            root.children(app.render_team_modals(cx))
        })
    }
}

#[gpui::test]
#[ignore = "launched by TestDesktopKeyboard in an isolated portable directory"]
fn team_keyboard_native(cx: &mut gpui::TestAppContext) {
    // The native service wakes the UI through a real SSE reader thread.
    cx.executor().allow_parking();
    let env = |name| std::env::var(name).unwrap();
    let dir = std::path::PathBuf::from(env("DEERFLOW_DESKTOP_FIXTURE"));
    assert!(dir.is_absolute() && dir.join("isolated.fixture").is_file());
    assert_eq!(dir, crate::identity::portable_root());
    assert_eq!(
        std::path::PathBuf::from(env("AGENT_TEAM_CONFIG")),
        dir.join("agent-team.toml")
    );
    let bin = std::path::PathBuf::from(env("DEERFLOW_TEST_TEAM_MCP"));
    let cli = TeamCliClient::new(bin.clone(), dir.join("agent-team.toml"), Default::default());
    let profiles = cli.list_profiles().unwrap();
    let daemon = waku_client::DaemonSupervisor::spawn(
        std::path::Path::new(&env("DEERFLOW_TEST_WAKU_DAEMON")),
        false,
    )
    .unwrap();
    cx.update(|cx| {
        crate::input::init(cx);
        crate::ui::menu::init(cx);
        crate::theme::init(cx);
    });
    let lang = env("DEERFLOW_TEST_LANG");
    let (page, cx) = cx.add_window_view(|window, cx| {
        let (owner, _) = Waku::build_window(window, cx, daemon);
        crate::i18n::set_language(if lang == "en" {
            crate::i18n::AppLanguage::English
        } else {
            crate::i18n::AppLanguage::SimplifiedChinese
        });
        owner.update(cx, |app, cx| {
            app.workspace_page = WorkspacePage::Team;
            let tw = &mut app.team_workbench;
            assert_eq!(tw.paths.config_path, dir.join("agent-team.toml"));
            tw.apply_profiles(profiles, cx);
            // Interrupt the first creation after the draft and roster are persisted.
            tw.paths.agent_team_bin = Some(dir.join("missing-program"));
            app.team_open_create_modal(window, cx);
        });
        cx.observe(&owner, |_, _, cx| cx.notify()).detach();
        Page {
            owner,
            approval: None,
            start: cx.focus_handle().tab_stop(true),
            frames: 0,
        }
    });
    let owner = cx.read_entity(&page, |p, _| p.owner.clone());
    cx.simulate_resize(gpui::size(px(1550.), px(1250.)));
    cx.run_until_parked();
    for key in [
        "deerflow.team.replace_lead",
        "deerflow.team.inherit_tools",
        "deerflow.team.mode_review",
        "deerflow.team.approval_by_node",
        "deerflow.team.workspace_title",
        "deerflow.team.choose_role",
        "deerflow.team.resume_preset",
        "deerflow.team.approval_manual",
        "common.deny",
    ] {
        let text = crate::i18n::label(key);
        assert_ne!(text, key);
        assert_eq!(
            text.chars().any(|c| ('\u{4e00}'..='\u{9fff}').contains(&c)),
            lang == "zh-CN",
            "{key} {text}"
        );
    }
    cx.simulate_keystrokes("k b shift-tab");
    cx.update(|w, cx| {
        owner.update(cx, |app, _| {
            assert!(app.team_workbench.modal_focus.accept.is_focused(w))
        })
    });
    cx.simulate_keystrokes("enter");
    cx.run_until_parked();
    cx.update(|w, cx| {
        owner.update(cx, |app, cx| {
            let tw = &mut app.team_workbench;
            assert!(
                tw.modal_error.is_some() && tw.setup.pending.is_some(),
                "draft {:?} error {:?}",
                tw.modal_team_name.read(cx).content(),
                tw.modal_error
            );
            tw.paths.agent_team_bin = Some(bin.clone());
            app.dismiss_team_modal(cx);
            app.team_open_create_modal(w, cx);
        })
    });
    cx.run_until_parked();
    cx.simulate_keystrokes("tab enter");
    cx.run_until_parked();
    cx.read_entity(&owner, |app, cx| {
        assert_eq!(app.team_workbench.modal_team_name.read(cx).content(), "kb")
    });
    cx.simulate_keystrokes("shift-tab shift-tab enter");
    cx.run_until_parked();
    let teams = cli.list_teams().unwrap();
    assert_eq!(teams.len(), 1);
    assert_eq!(teams[0].name, "kb");
    eprintln!("keyboard {lang} creation and recovery passed");

    let team = cli
        .create_team(
            "Roles",
            "",
            "keyboard-roles",
            &serde_json::json!({"completionPolicy":"free","members":[
            {"name":"One","profile":"desktop","seat":"lead","role":"keyboard-role","permission":"ask"},
            {"name":"Two","profile":"desktop","seat":"worker","role":"keyboard-role","permission":"ask"}]}),
        )
        .unwrap();
    let detail = cli.show_team(&team.id).unwrap();
    let worker = detail
        .members
        .iter()
        .find(|m| m.name == "Two")
        .unwrap()
        .clone();
    cx.update(|w, cx| {
        owner.update(cx, |app, cx| {
            let tw = &mut app.team_workbench;
            tw.teams = cli.list_teams().unwrap();
            tw.selected_team_id = Some(team.id.clone());
            tw.team_detail = Some(detail);
            app.team_edit_member(worker.clone(), w, cx);
        })
    });
    cx.run_until_parked();
    cx.read_entity(&owner, |app, _| {
        let setup = &app.team_workbench.setup;
        assert!(setup.valid_role(), "{:?}", setup.probe_error);
        assert_eq!(setup.role, "keyboard-role");
    });
    let before = cx.read_entity(&page, |p, _| p.frames);
    let probes = super::super::client::PROBES.with(|n| n.get());
    let generation = cx.read_entity(&owner, |app, _| app.team_workbench.setup.probe_generation);
    for i in 0..32 {
        cx.simulate_resize(gpui::size(px(1550. + (i % 2) as f32), px(1250.)));
        cx.run_until_parked();
    }
    for _ in 0..5 {
        owner.update(cx, |app, cx| app.team_refresh_all(true, cx));
        cx.run_until_parked();
    }
    let frames = cx.read_entity(&page, |p, _| p.frames) - before;
    assert!(frames >= 32);
    cx.read_entity(&owner, |app, _| {
        let tw = &app.team_workbench;
        assert_eq!(tw.setup.probe_generation, generation);
        assert!(
            tw.add_member_team_id.is_some() && tw.error.is_none(),
            "{:?}",
            tw.error
        );
    });
    assert_eq!(probes, super::super::client::PROBES.with(|n| n.get()));
    eprintln!("F06 {lang} rendered frames={frames} polls=5 inspect=0");
    cx.simulate_keystrokes("tab tab enter");
    cx.run_until_parked();
    cx.read_entity(&owner, |app, _| {
        assert_eq!(app.team_workbench.setup.seat, "lead")
    });
    cx.simulate_keystrokes("tab tab tab space");
    cx.run_until_parked();
    cx.read_entity(&owner, |app, _| {
        assert!(app.team_workbench.setup.replace_lead)
    });
    for _ in 0..40 {
        if cx.update(|w, cx| {
            owner.update(cx, |app, _| {
                app.team_workbench.modal_focus.accept.is_focused(w)
            })
        }) {
            break;
        }
        cx.simulate_keystrokes("tab");
    }
    cx.update(|w, cx| {
        owner.update(cx, |app, _| {
            assert!(app.team_workbench.modal_focus.accept.is_focused(w))
        })
    });
    cx.simulate_keystrokes("enter");
    cx.run_until_parked();
    cx.read_entity(&owner, |app, _| {
        assert!(
            !app.team_workbench.modal_open(),
            "{:?}",
            app.team_workbench.modal_error
        )
    });
    let detail = cli.show_team(&team.id).unwrap();
    let leads: Vec<_> = detail.members.iter().filter(|m| m.seat == "lead").collect();
    assert_eq!(leads.len(), 1);
    assert_eq!(leads[0].id, worker.id);
    eprintln!("keyboard {lang} replace lead passed");

    // Exercise the actual composer row, including the keyboard-focusable
    // menu triggers. The coordinator and workspace are disposable fixtures.
    for width in [980., 1276., 1550.] {
        cx.simulate_resize(gpui::size(px(width), px(800.)));
        cx.run_until_parked();
        for selector in ["team-mode", "team-approval", "team-workspace"] {
            let bounds = cx
                .debug_bounds(selector)
                .unwrap_or_else(|| panic!("missing {selector}"));
            assert!(
                bounds.left() >= px(0.)
                    && bounds.right() <= px(width)
                    && bounds.size.height > px(0.)
                    && bounds.bottom() <= px(800.),
                "{selector}: {bounds:?}"
            );
        }
    }
    for selector in ["team-mode", "team-approval", "team-workspace"] {
        let anchor = cx.debug_bounds(selector).unwrap().center();
        cx.simulate_mouse_down(anchor, MouseButton::Left, gpui::Modifiers::none());
        cx.run_until_parked();
        let handle = owner.update(cx, |app, cx| app.team_menu_handle(selector, cx));
        assert!(handle.is_open(), "{selector}");
        // GPUI's test window has no platform frame loop. The shared dropdown
        // transfers focus after the deferred menu has joined the dispatch tree.
        for _ in 0..2 {
            cx.update(|window, cx| window.simulate_next_frame(cx));
            cx.run_until_parked();
        }
        cx.update(|window, _| assert!(handle.focus_handle().is_focused(window), "{selector}"));
        cx.simulate_keystrokes("escape");
        cx.run_until_parked();
        assert!(!handle.is_open(), "{selector}");
        cx.update(|window, _| {
            assert!(
                handle.trigger_focus_handle().is_focused(window),
                "{selector}"
            )
        });
    }
    cx.update(|_, cx| {
        owner.update(cx, |app, cx| {
            app.team_workbench.select_thread(team.id.clone(), None, cx);
            app.team_workbench.setup.free = true;
            app.team_workbench.setup.audience = Audience::One(worker.id.clone());
        })
    });
    cx.run_until_parked();
    let ids = std::slice::from_ref(&worker.id);
    assert!(cx.debug_bounds("team-access").is_none());
    assert!(cx.debug_bounds("team-grant-paths").is_none());
    cx.read_entity(&owner, |app, _| {
        let tw = &app.team_workbench;
        assert_eq!(tw.turn_policy(ids), "free");
        assert_eq!(tw.turn_profiles(ids).len(), 1);
        assert!(tw.check_turn(ids).is_ok());
    });
    assert_eq!(
        cli.show_team(&team.id).unwrap().team.revision,
        detail.team.revision
    );
    eprintln!("composer {lang} policy, approval label, workspace and directory pin verified");

    let mut thread = None;
    for reject in [true, false] {
        let body = format!("single-write_file-{reject}");
        owner.update(cx, |app, cx| {
            let tw = &mut app.team_workbench;
            tw.composer_input
                .update(cx, |i, cx| i.set_content(body.clone(), cx));
            assert_eq!(tw.participants(cx).unwrap(), ids);
            assert!(tw.check_turn(ids).is_ok());
            assert!(!tw.busy() && !tw.running());
            // The Go fixture runs the coordinator in-process, without the
            // CLI's service lock. Do not spawn a competing second scheduler.
            tw.supervisor.observe_service(true);
            app.team_submit_composer(cx);
        });
        cx.run_until_parked();
        let root = cx.read_entity(&owner, |app, cx| {
            let tw = &app.team_workbench;
            assert!(tw.error.is_none(), "{:?}", tw.error);
            assert!(tw.composer_input.read(cx).content().is_empty());
            tw.selected_task_root.clone().unwrap()
        });
        eprintln!("Submitted {lang} with inherited scope");
        assert_eq!(thread.get_or_insert(root.clone()), &root);
        let deadline = Instant::now() + Duration::from_secs(45);
        let mut decided = false;
        loop {
            let turns = cli.timeline(&root).unwrap();
            let turn = turns.last().unwrap();
            assert_eq!(turn.body, body);
            if turn.status == "completed" {
                assert!(decided);
                assert_eq!(
                    turn.steps[0].grant["writeDirectories"],
                    serde_json::json!(["."])
                );
                assert!(turn.steps[0].grant["writeFiles"].is_null());
                break;
            }
            assert!(
                Instant::now() < deadline
                    && !matches!(
                        turn.status.as_str(),
                        "failed" | "blocked" | "paused" | "cancelled"
                    ),
                "{} {}",
                turn.status,
                turn.note
            );
            for task in turn
                .steps
                .iter()
                .filter_map(|s| s.task.as_ref())
                .filter(|t| !t.waiting.is_empty())
            {
                assert!(!decided);
                let prompt = task.waiting[0].parsed_permission().unwrap();
                assert_eq!(prompt.approval["operation"], "write_file");
                assert!(
                    prompt.approval["normalizedTarget"]
                        .as_str()
                        .unwrap()
                        .contains("declined.md")
                );
                cx.update(|w, cx| {
                    page.update(cx, |p, cx| {
                        p.approval = Some(task.clone());
                        w.focus(&p.start, cx);
                        cx.notify()
                    })
                });
                cx.run_until_parked();
                // The remembered approval sits between Allow once and Reject.
                assert_eq!(
                    prompt
                        .options
                        .iter()
                        .map(|o| o.kind.as_str())
                        .collect::<Vec<_>>(),
                    ["allow_once", "remember_team"]
                );
                cx.simulate_keystrokes(if reject { "tab tab tab" } else { "tab" });
                #[cfg(target_os = "windows")]
                {
                    let allow = prompt
                        .options
                        .iter()
                        .position(|o| o.kind == "allow_once")
                        .unwrap();
                    let yes = format!("team-approve-0-{allow}-{}", task.root);
                    let no = format!("team-reject-0-{}", task.root);
                    let (focused, other) = if reject { (&no, &yes) } else { (&yes, &no) };
                    let theme = cx.update(|window, cx| {
                        window.draw(cx).clear(cx);
                        Theme::current(cx)
                    });
                    let style = deerflow_settings::button_style(focused);
                    assert_eq!(style.border_widths.top, px(2.).into());
                    assert_eq!(style.border_color, Some(theme.accent));
                    assert_eq!(
                        deerflow_settings::button_style(other).border_widths.top,
                        px(1.).into()
                    );
                    eprintln!("keyboard {lang} focus ring 2px, sibling 1px, reject={reject}");
                }
                cx.simulate_keystrokes("enter");
                cx.run_until_parked();
                cx.read_entity(&owner, |app, _| {
                    assert!(
                        app.team_workbench.error.is_none(),
                        "{:?}",
                        app.team_workbench.error
                    )
                });
                decided = true;
            }
            std::thread::sleep(Duration::from_millis(200));
        }
        let file = dir.join("project/docs/declined.md");
        if reject {
            assert!(!file.exists());
            page.update(cx, |p, cx| {
                p.approval = None;
                cx.notify()
            });
            owner.update(cx, |app, cx| app.team_refresh_all(false, cx));
            cx.run_until_parked();
        } else {
            assert_eq!(std::fs::read_to_string(file).unwrap(), "do not write")
        }
        eprintln!("keyboard {lang} reject={reject} verified");
    }
    cx.update(|_, cx| {
        owner.update(cx, |app, _| {
            if let Some(mut stream) = app.team_workbench.event_stream.take() {
                stream.stop();
            }
        })
    });
    eprintln!("keyboard complete {lang}");
    verify_folder_switch(&dir, &bin);
}

fn verify_folder_switch(root: &std::path::Path, bin: &std::path::Path) {
    use super::super::{
        TeamPaths, TeamSupervisor, config_file::TeamConfigDoc, config_save, workspace,
    };
    let mut paths = TeamPaths::discover();
    let mut base = TeamConfigDoc::load(&root.join("agent-team.toml")).unwrap();
    paths.config_path = root.join("another-node.toml");
    paths.tokens_path = root.join("another-tokens.json");
    base.database = root.join("another-node.db").display().to_string();
    std::fs::write(&paths.config_path, base.to_toml_string()).unwrap();
    let validate = |p: &std::path::Path| {
        TeamCliClient::new(bin.to_owned(), p.to_owned(), Default::default()).validate_config()
    };
    let cli = TeamCliClient::new(
        bin.to_owned(),
        paths.config_path.clone(),
        Default::default(),
    );
    let mut doc = TeamConfigDoc::load(&paths.config_path).unwrap();
    let original = cli.list_profiles().unwrap().remove(0);
    let selected = root.join("project/docs");
    doc.profiles.get_mut("desktop").unwrap().workspace = selected.display().to_string();
    let supervisor = TeamSupervisor::new();
    workspace::verify_switch(&cli, &original, &doc, &supervisor, false).unwrap();
    let (_, nodes) = config_save::save_checked(
        &paths,
        &doc,
        &Default::default(),
        &Default::default(),
        validate,
        || Ok(()),
    )
    .unwrap();
    assert_eq!(std::path::Path::new(&nodes[0].workspace), selected);
    assert_ne!(nodes[0].connection_revision, original.connection_revision);
    assert_eq!(nodes[0].permission, original.permission);
    assert!(workspace::verify_switch(&cli, &original, &doc, &supervisor, false).is_err());
    eprintln!("Workspace switch verified with a fresh profile revision and unchanged ceiling");
}
