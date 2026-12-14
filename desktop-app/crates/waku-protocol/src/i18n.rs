//! Shared locale selection and translation access.

use serde::{Deserialize, Serialize};

/// The language preference Waku persists. `System` resolves to one of the
/// locales Waku deliberately ships today.
#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum AppLanguage {
    System,
    English,
    SimplifiedChinese,
    Japanese,
}

impl AppLanguage {
    pub const ALL: [Self; 4] = [
        Self::System,
        Self::English,
        Self::SimplifiedChinese,
        Self::Japanese,
    ];

    pub fn locale(self) -> &'static str {
        match self.resolved() {
            Self::System => unreachable!("system language always resolves to a shipped locale"),
            Self::English => "en",
            Self::SimplifiedChinese => "zh-CN",
            Self::Japanese => "ja",
        }
    }

    /// Explicit language names are autonyms so the selector remains
    /// understandable even when the current locale is unfamiliar.
    pub fn label(self) -> String {
        match self {
            Self::System => translate("language.system"),
            Self::English => "English".to_owned(),
            Self::SimplifiedChinese => "简体中文".to_owned(),
            Self::Japanese => "日本語".to_owned(),
        }
    }

    pub fn resolved(self) -> Self {
        match self {
            Self::System => Self::from_system(),
            explicit => explicit,
        }
    }

    fn from_system() -> Self {
        Self::from_locale_id(&system_locale())
    }

    fn from_locale_id(locale: &str) -> Self {
        let locale = locale.replace('_', "-").to_ascii_lowercase();
        if locale == "zh-cn" || locale == "zh-sg" || locale.starts_with("zh-hans") {
            Self::SimplifiedChinese
        } else if locale == "ja" || locale.starts_with("ja-") {
            Self::Japanese
        } else {
            Self::English
        }
    }
}

impl Default for AppLanguage {
    fn default() -> Self {
        Self::SimplifiedChinese
    }
}

pub fn set_language(language: AppLanguage) {
    rust_i18n::set_locale(language.locale());
}

pub fn translate(key: &str) -> String {
    rust_i18n::t!(key).into_owned()
}

/// Unformatted UI labels use the embedded catalog's static strings. This
/// keeps status/choice helpers allocation-free and safe to pass to GPUI.
/// A missing key has an owned diagnostic, so return the key itself instead.
pub fn label(key: &'static str) -> &'static str {
    match rust_i18n::t!(key) {
        std::borrow::Cow::Borrowed(text) => {
            debug_assert!(
                !text.contains("%{"),
                "label({key}) requires a static translation. Use tr! with arguments"
            );
            text
        }
        std::borrow::Cow::Owned(_) => key,
    }
}

pub fn uses_east_asian_date_format() -> bool {
    locale_uses_east_asian_date_format(&rust_i18n::locale())
}

fn locale_uses_east_asian_date_format(locale: &str) -> bool {
    matches!(locale, "zh-CN" | "ja")
}

#[cfg(target_os = "macos")]
fn system_locale() -> String {
    use objc2_foundation::NSLocale;

    NSLocale::preferredLanguages()
        .firstObject()
        .map(|locale| locale.to_string())
        .unwrap_or_else(|| "en".to_owned())
}

#[cfg(not(target_os = "macos"))]
fn system_locale() -> String {
    std::env::var("LC_ALL")
        .or_else(|_| std::env::var("LC_MESSAGES"))
        .or_else(|_| std::env::var("LANG"))
        .unwrap_or_else(|_| "en".to_owned())
        .split('.')
        .next()
        .unwrap_or("en")
        .to_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_desktop_catalogs_match_before_fallback() {
        use std::collections::BTreeSet;
        fn keys(yaml: &str) -> BTreeSet<&str> {
            let mut keys = BTreeSet::new();
            for line in yaml.lines().filter(|line| line.starts_with(|c: char| c.is_ascii_lowercase())) {
                let (key, _) = line.split_once(':').expect("expected a flat translation key");
                assert!(keys.insert(key), "duplicate translation key {key}");
            }
            keys
        }
        fn parameters(text: &str) -> Vec<&str> {
            let mut args: Vec<_> = text.split("%{").skip(1)
                .map(|arg| arg.split_once('}').expect("missing closing brace").0)
                .collect();
            args.sort_unstable();
            args
        }
        let [en, zh, _] = crate::_LOCALE_SOURCES;
        let english = keys(en);
        let chinese = keys(zh);
        let missing = english.symmetric_difference(&chinese).collect::<Vec<_>>();
        assert!(missing.is_empty(), "unpaired translations {missing:?}");
        for key in english {
            let en = rust_i18n::t!(key, locale = "en");
            let zh = rust_i18n::t!(key, locale = "zh-CN");
            assert!(!en.trim().is_empty() && !zh.trim().is_empty(), "{key}");
            assert_eq!(parameters(&en), parameters(&zh), "{key}");
        }
    }

    #[cfg(debug_assertions)]
    #[test]
    #[should_panic(expected = "requires a static translation")]
    fn label_rejects_templates() {
        let key = "errors.delete_session";
        let _ = label(key);
    }

    #[test]
    fn language_locale_ids_are_supported() {
        assert_eq!(AppLanguage::English.locale(), "en");
        assert_eq!(AppLanguage::SimplifiedChinese.locale(), "zh-CN");
        assert_eq!(AppLanguage::Japanese.locale(), "ja");
        let locales = rust_i18n::available_locales!();
        assert_eq!(locales.len(), 3);
        assert!(locales.iter().any(|locale| locale.as_ref() == "en"));
        assert!(locales.iter().any(|locale| locale.as_ref() == "zh-CN"));
        assert!(locales.iter().any(|locale| locale.as_ref() == "ja"));
    }

    #[test]
    fn language_names_are_autonyms() {
        assert_eq!(AppLanguage::English.label(), "English");
        assert_eq!(AppLanguage::SimplifiedChinese.label(), "简体中文");
        assert_eq!(AppLanguage::Japanese.label(), "日本語");
    }

    #[test]
    fn simplified_chinese_is_default_and_explicit_system_preference_is_preserved() {
        assert_eq!(AppLanguage::default(), AppLanguage::SimplifiedChinese);
        assert_eq!(AppLanguage::default().locale(), "zh-CN");
        assert_eq!(
            serde_json::to_string(&AppLanguage::default()).unwrap(),
            r#""simplified-chinese""#
        );
        assert_eq!(
            serde_json::from_str::<AppLanguage>(r#""system""#).unwrap(),
            AppLanguage::System
        );
        assert_eq!(
            serde_json::to_string(&AppLanguage::System).unwrap(),
            r#""system""#
        );
        assert!(matches!(
            AppLanguage::System.locale(),
            "en" | "zh-CN" | "ja"
        ));
    }

    #[test]
    fn japanese_system_locales_are_detected() {
        assert_eq!(AppLanguage::from_locale_id("ja"), AppLanguage::Japanese);
        assert_eq!(AppLanguage::from_locale_id("ja_JP"), AppLanguage::Japanese);
    }

    #[test]
    fn japanese_and_simplified_chinese_use_east_asian_dates() {
        assert!(locale_uses_east_asian_date_format("ja"));
        assert!(locale_uses_east_asian_date_format("zh-CN"));
        assert!(!locale_uses_east_asian_date_format("en"));
    }

    #[test]
    fn simplified_chinese_system_locales_are_detected_without_enabling_traditional_chinese() {
        assert_eq!(
            AppLanguage::from_locale_id("zh-Hans-CN"),
            AppLanguage::SimplifiedChinese
        );
        assert_eq!(
            AppLanguage::from_locale_id("zh_SG"),
            AppLanguage::SimplifiedChinese
        );
        assert_eq!(
            AppLanguage::from_locale_id("zh-Hant-TW"),
            AppLanguage::English
        );
    }

    #[test]
    fn translations_are_complete_and_interpolate_naturally() {
        assert_eq!(
            &*rust_i18n::t!("settings.daemon", locale = "en"),
            "Server connection"
        );
        assert_eq!(
            &*rust_i18n::t!("daemon.expose_title", locale = "en"),
            "Expose managed daemon"
        );
        assert_eq!(
            &*rust_i18n::t!("settings.general", locale = "zh-CN"),
            "通用"
        );
        assert_eq!(
            &*rust_i18n::t!(
                "computer_use.allow_control",
                locale = "zh-CN",
                app = "Finder"
            ),
            "允许 Waku 控制“Finder”吗？"
        );
        assert_eq!(
            &*rust_i18n::t!("session.rewound", locale = "zh-CN", turn = 3),
            "已回退到第 3 轮任务之前"
        );
        assert_eq!(&*rust_i18n::t!("settings.general", locale = "ja"), "一般");
        assert_eq!(
            &*rust_i18n::t!("computer_use.allow_control", locale = "ja", app = "Finder"),
            "Waku に「Finder」の操作を許可しますか？"
        );
        assert_eq!(
            &*rust_i18n::t!("session.rewound", locale = "ja", turn = 3),
            "タスクをターン 3 の前まで巻き戻しました"
        );
    }

    #[test]
    fn task_creation_copy_uses_task_terminology() {
        assert_eq!(&*rust_i18n::t!("menu.new_task", locale = "en"), "New Task");
        assert_eq!(
            &*rust_i18n::t!("command_palette.new_task", locale = "en"),
            "New task"
        );
        assert_eq!(
            &*rust_i18n::t!("providers.disabled_for_new_tasks", locale = "en"),
            "Disabled for new tasks"
        );
    }

    #[test]
    fn sidebar_and_settings_team_translations() {
        assert_eq!(
            &*rust_i18n::t!("sidebar.new_session", locale = "zh-CN"),
            "新会话"
        );
        assert_eq!(
            &*rust_i18n::t!("sidebar.team", locale = "zh-CN"),
            "团队任务"
        );
        assert_eq!(&*rust_i18n::t!("settings.team", locale = "zh-CN"), "团队");
        assert_eq!(
            &*rust_i18n::t!("sidebar.new_session", locale = "en"),
            "New Chat"
        );
        assert_eq!(
            &*rust_i18n::t!("sidebar.team", locale = "en"),
            "Team tasks"
        );
        assert_eq!(&*rust_i18n::t!("settings.team", locale = "en"), "Team");
    }
}
