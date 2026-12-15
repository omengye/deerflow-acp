use super::*;

/// A dialog owns its own tab order. GPUI tab groups sort controls together,
/// but focus_next/focus_prev still traverse the entire window.
pub(super) struct ModalFocus {
    scope: FocusHandle,
    pub(super) cancel: FocusHandle,
    pub(super) accept: FocusHandle,
    previous: Option<FocusHandle>,
}

impl ModalFocus {
    pub(super) fn new(cx: &mut App) -> Self {
        Self {
            scope: cx.focus_handle(),
            cancel: cx.focus_handle().tab_stop(true),
            accept: cx.focus_handle().tab_stop(true),
            previous: None,
        }
    }

    pub(super) fn enter(&mut self, field: Option<FocusHandle>, window: &mut Window, cx: &mut App) {
        self.previous = window.focused(cx);
        window.focus(field.as_ref().unwrap_or(&self.cancel), cx);
    }

    /// A deleted row cannot receive focus when its dialog closes.
    pub(super) fn return_to(&mut self, focus: FocusHandle) {
        self.previous = Some(focus);
    }

    fn restore(&mut self, window: &mut Window, cx: &mut App) {
        if let Some(previous) = self.previous.take()
            && self.scope.contains_focused(window, cx)
        {
            window.focus(&previous, cx);
        }
    }

    pub(super) fn surface<E: 'static>(
        &self,
        id: &'static str,
        field: Option<FocusHandle>,
        dismiss: fn(&mut E, &mut Context<E>),
        cx: &mut Context<E>,
    ) -> Stateful<Div> {
        let first = field.unwrap_or_else(|| self.cancel.clone());
        let last = self.accept.clone();
        let scope = self.scope.clone();
        div()
            .id(id)
            .absolute()
            .inset_0()
            .occlude()
            .flex()
            .items_center()
            .justify_center()
            .track_focus(&self.scope)
            .tab_index(1)
            .tab_group()
            .tab_stop(false)
            // TextInput translates Escape into an action before key-down.
            .capture_action(cx.listener(move |this, _: &crate::input::Clear, _, cx| {
                cx.stop_propagation();
                dismiss(this, cx);
            }))
            .capture_key_down(cx.listener(move |this, event: &KeyDownEvent, window, cx| {
                if event.keystroke.key == "escape" {
                    cx.stop_propagation();
                    dismiss(this, cx);
                } else if is_tab(event) {
                    let backwards = event.keystroke.modifiers.shift;
                    if backwards && (first.is_focused(window) || scope.is_focused(window)) {
                        window.focus(&last, cx);
                    } else if !backwards && last.is_focused(window) {
                        window.focus(&first, cx);
                    } else if backwards {
                        window.focus_prev(cx);
                    } else {
                        window.focus_next(cx);
                    }
                    window.prevent_default();
                    cx.stop_propagation();
                }
            }))
    }
}

fn is_tab(event: &KeyDownEvent) -> bool {
    let mut modifiers = event.keystroke.modifiers;
    modifiers.shift = false;
    event.keystroke.key == "tab" && !modifiers.modified()
}

impl TeamWorkbench {
    pub(super) fn clear_page_modals(&mut self) {
        self.team_editor = None;
        self.add_member_team_id = None;
        self.confirm = None;
        self.modal_error = None;
    }

    pub(super) fn modal_open(&self) -> bool {
        self.work.dialog.is_some()
            || self.team_editor.is_some()
            || self.add_member_team_id.is_some()
            || self.confirm.is_some()
    }

    // Refreshing profiles can remove the currently focused button. Never
    // send the next keystroke to the page behind the dialog.
    pub(in super::super) fn modal_fallback_focus(&self) -> Option<FocusHandle> {
        self.modal_open().then(|| self.modal_focus.cancel.clone())
    }
}

impl Waku {
    pub(super) fn dismiss_team_modal(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        tw.clear_page_modals();
        tw.work.dialog = None;
        tw.escape_stop.clear();
        cx.notify();
    }

    /// Runs for synchronous dismissal as well as background completion and
    /// selection changes. Thread dialogs can also open from the local sidebar.
    pub(in super::super) fn sync_team_modal_focus(&mut self, window: &mut Window, cx: &mut App) {
        let tw = &mut self.team_workbench;
        if self.workspace_page != WorkspacePage::Team {
            tw.clear_page_modals();
        }
        if !tw.modal_open() {
            tw.modal_focus.restore(window, cx);
        }
    }

    /// Bubble only after controls such as the @ picker have had first refusal.
    pub(in super::super) fn workspace_tab(event: &KeyDownEvent, window: &mut Window, cx: &mut App) {
        // A cached menu can outlive its sidebar. Only the focused dispatch
        // path tells us whether a menu currently owns the keyboard.
        if !is_tab(event) || window.is_action_available(&DismissMenu, cx) {
            return;
        }
        if event.keystroke.modifiers.shift {
            window.focus_prev(cx);
        } else {
            window.focus_next(cx);
        }
        window.prevent_default();
        cx.stop_propagation();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct Dialog {
        focus: ModalFocus,
        trigger: FocusHandle,
        field: Entity<TextInput>,
        open: bool,
        editing: bool,
        background_actions: usize,
    }

    impl Dialog {
        fn dismiss(&mut self, cx: &mut Context<Self>) {
            self.open = false;
            cx.notify();
        }
    }

    impl Render for Dialog {
        fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
            if !self.open {
                self.focus.restore(window, cx);
            }
            let page = div()
                .id("page")
                .size_full()
                .track_focus(&self.trigger)
                .on_action(cx.listener(|this, _: &crate::NewSession, _, _| {
                    this.background_actions += 1;
                }))
                .on_click(cx.listener(|this, _, _, _| this.background_actions += 1));
            div()
                .relative()
                .size_full()
                .child(page)
                .when(self.open, |root| {
                    let field = self.editing.then(|| self.field.read(cx).focus());
                    root.child(
                        self.focus
                            .surface("test-dialog", field, Self::dismiss, cx)
                            .when(self.editing, |card| card.child(self.field.clone()))
                            .child(div().id("cancel").track_focus(&self.focus.cancel))
                            .child(div().id("accept").track_focus(&self.focus.accept)),
                    )
                })
        }
    }

    #[gpui::test]
    fn modal_blocks_background_actions_and_cycles_focus(cx: &mut gpui::TestAppContext) {
        cx.update(|cx| {
            crate::input::init(cx);
            cx.bind_keys([gpui::KeyBinding::new("ctrl-n", crate::NewSession, None)]);
        });
        let (view, cx) = cx.add_window_view(|window, cx| Dialog {
            focus: ModalFocus::new(cx),
            trigger: cx.focus_handle().tab_stop(true),
            field: cx.new(|cx| TextInput::new(window, cx).tab_stop(0)),
            open: false,
            editing: false,
            background_actions: 0,
        });
        let (trigger, cancel, accept, field) = cx.read_entity(&view, |v, cx| {
            (
                v.trigger.clone(),
                v.focus.cancel.clone(),
                v.focus.accept.clone(),
                v.field.read(cx).focus(),
            )
        });
        cx.update(|window, cx| window.focus(&trigger, cx));
        for editing in [false, true] {
            cx.update(|window, cx| {
                view.update(cx, |v, cx| {
                    v.editing = editing;
                    v.open = true;
                    v.focus.enter(editing.then(|| field.clone()), window, cx);
                    cx.notify();
                })
            });
            cx.run_until_parked();
            let first = if editing { &field } else { &cancel };
            cx.update(|window, _| assert!(first.is_focused(window)));
            cx.simulate_keystrokes("ctrl-n shift-tab");
            cx.update(|window, _| assert!(accept.is_focused(window)));
            cx.simulate_keystrokes("tab");
            cx.update(|window, _| assert!(first.is_focused(window)));
            if editing {
                cx.simulate_keystrokes("tab");
                cx.update(|window, _| assert!(cancel.is_focused(window)));
                cx.simulate_keystrokes("shift-tab");
                cx.update(|window, _| assert!(field.is_focused(window)));
            }
            cx.simulate_keystrokes("escape");
            cx.update(|window, _| assert!(trigger.is_focused(window)));
            cx.read_entity(&view, |v, _| assert!(!v.open));
        }
        cx.update(|window, cx| {
            view.update(cx, |v, cx| {
                v.open = true;
                v.focus.enter(None, window, cx);
                cx.notify();
            })
        });
        cx.run_until_parked();
        let header = point(px(12.), px(12.));
        cx.simulate_click(header, gpui::Modifiers::none());
        cx.read_entity(&view, |v, _| assert_eq!(v.background_actions, 0));
        view.update(cx, Dialog::dismiss);
        cx.run_until_parked();
        cx.simulate_click(header, gpui::Modifiers::none());
        cx.simulate_keystrokes("ctrl-n");
        cx.read_entity(&view, |v, _| assert_eq!(v.background_actions, 2));
    }
}
