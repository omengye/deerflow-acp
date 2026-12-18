//! Native, non-visual integration check. Pump COM only on this test thread.

use super::{Webview, observe_navigation};
use crate::browser::{PREVIEW_URL, preview::Navigation};
use std::cell::Cell;
use std::sync::mpsc;
use webview2_com::{Microsoft::Web::WebView2::Win32::*, *};
use windows::Win32::{
    Foundation::{HWND, RECT},
    Graphics::DirectComposition::{DCompositionCreateDevice, IDCompositionDevice},
    System::Com::{COINIT_APARTMENTTHREADED, CoInitializeEx, CoUninitialize},
    UI::WindowsAndMessaging::*,
};
use windows::core::{HSTRING, IUnknown, Interface, PCWSTR, w};

struct TestWindow(HWND, usize);

impl Drop for TestWindow {
    fn drop(&mut self) {
        unsafe {
            let _ = KillTimer(None, self.1);
            let _ = DestroyWindow(self.0);
            CoUninitialize();
        }
    }
}

unsafe extern "system" fn timeout(_: HWND, _: u32, _: usize, _: u32) {
    unsafe { PostQuitMessage(1) };
}

fn run_script(web: &Webview, script: &str) -> bool {
    let (tx, rx) = mpsc::channel();
    web.inject_preview(script, move |success| {
        let _ = tx.send(success);
    })
    .unwrap();
    wait_with_pump(rx).unwrap()
}

pub(crate) fn check_webview2_preview(script: &str) {
    let profile = tempfile::tempdir().unwrap();
    let data = HSTRING::from(profile.path());
    unsafe {
        CoInitializeEx(None, COINIT_APARTMENTTHREADED).ok().unwrap();
        let parent = CreateWindowExW(
            WINDOW_EX_STYLE::default(),
            w!("STATIC"),
            w!("preview-test"),
            WS_POPUP,
            0,
            0,
            640,
            480,
            None,
            None,
            None,
            None,
        )
        .unwrap();
        let window = TestWindow(parent, SetTimer(None, 0, 30_000, Some(timeout)));
        assert_ne!(window.1, 0);
        let (tx, rx) = mpsc::channel();
        let ready =
            CreateCoreWebView2EnvironmentCompletedHandler::create(Box::new(move |ok, env| {
                let _ = tx.send(ok.map(|_| env.unwrap()));
                Ok(())
            }));
        CreateCoreWebView2EnvironmentWithOptions(
            PCWSTR::null(),
            &data,
            None::<&ICoreWebView2EnvironmentOptions>,
            &ready,
        )
        .unwrap();
        let env: ICoreWebView2Environment3 = wait_with_pump(rx).unwrap().unwrap().cast().unwrap();
        let (tx, rx) = mpsc::channel();
        let ready = CreateCoreWebView2CompositionControllerCompletedHandler::create(Box::new(
            move |ok, controller| {
                let _ = tx.send(ok.map(|_| controller.unwrap()));
                Ok(())
            },
        ));
        env.CreateCoreWebView2CompositionController(parent, &ready)
            .unwrap();
        let composition = wait_with_pump(rx).unwrap().unwrap();
        let device: IDCompositionDevice = DCompositionCreateDevice(None).unwrap();
        let target = device.CreateTargetForHwnd(parent, true).unwrap();
        let visual = device.CreateVisual().unwrap();
        target.SetRoot(&visual).unwrap();
        composition
            .SetRootVisualTarget(&visual.cast::<IUnknown>().unwrap())
            .unwrap();
        device.Commit().unwrap();
        let controller: ICoreWebView2Controller = composition.cast().unwrap();
        controller
            .SetBounds(RECT {
                left: 0,
                top: 0,
                right: 640,
                bottom: 480,
            })
            .unwrap();
        controller.SetIsVisible(true).unwrap();
        let web = Webview(controller.CoreWebView2().unwrap());

        // Go through the same native event adapters as the panel. Checking
        // location.href alone cannot catch WebView2's empty Source at commit.
        let (tx, rx) = mpsc::channel();
        let state = Cell::new(Navigation::Waiting);
        observe_navigation(
            &web.0,
            Box::new(move |event, url| {
                if let Some(next) = state.get().on_load(event, &url) {
                    state.set(next);
                    if !matches!(next, Navigation::Loading(_)) {
                        let _ = tx.send(next);
                    }
                }
            }),
        )
        .unwrap();
        web.load_url(PREVIEW_URL).unwrap();
        let state = wait_with_pump(rx).unwrap();
        let Navigation::Injecting(id) = state else {
            panic!("shell navigation failed: {state:?}")
        };
        assert_eq!(
            state.on_injected(id, run_script(&web, script)),
            Some(Navigation::Ready)
        );
        assert!(run_script(
            &web,
            r#"(() => {
            const frame = document.querySelector('iframe');
            return frame.getAttribute('sandbox') === '' && frame.clientHeight > 0
                && frame.srcdoc.includes('<h1>预览</h1>') && !!document.querySelector('button');
        })()"#
        ));
        assert!(!run_script(
            &web,
            "throw new Error('test injection failure')"
        ));
        controller.Close().unwrap();
    }
}
