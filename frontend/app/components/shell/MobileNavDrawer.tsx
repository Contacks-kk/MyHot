import { useEffect } from "react";
import { Link, useLocation } from "react-router";
import type { Locale } from "../../lib/i18n";
import { IconClose, IconGrid } from "../icons";
import { mobileDrawerSections, sidebarIsActive } from "./nav";
import { ThemeSwitch } from "./ThemeSwitch";

/** Render the shared mobile slide-out navigation drawer for workspace tools and history links. */
export function MobileNavDrawer({
  open,
  onClose,
  locale,
}: {
  open: boolean;
  onClose: () => void;
  locale: Locale;
}) {
  const { pathname } = useLocation();
  const isEn = locale === "en";
  const sections = mobileDrawerSections(locale);

  // Close mobile navigation drawer on Escape key
  useEffect(() => {
    if (!open) {
      return;
    }

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        onClose();
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
    };
  }, [open, onClose]);

  return (
    <div
      className={`fixed inset-0 z-50 transition-opacity duration-300 lg:hidden ${
        open ? "pointer-events-auto opacity-100" : "pointer-events-none opacity-0"
      }`}
      aria-hidden={!open}
    >
      <div
        className="absolute inset-0 bg-black/40 backdrop-blur-[2px]"
        onClick={onClose}
      />

      <aside
        className={`absolute inset-y-0 left-0 flex w-[280px] max-w-[82vw] flex-col border-r border-line bg-surface shadow-2xl transition-transform duration-300 ease-out ${
          open ? "translate-x-0" : "-translate-x-full"
        }`}
      >
        <div className="flex h-14 items-center justify-between border-b border-line px-4">
          <div className="flex items-center gap-2">
            <IconGrid size={16} className="text-accent" />
            <span className="text-[14px] font-semibold text-ink">
              {isEn ? "Menu" : "功能导航"}
            </span>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label={isEn ? "Close menu" : "关闭菜单"}
            className="flex size-8 items-center justify-center rounded-full text-ink-3 transition-colors hover:bg-bg-sunk hover:text-ink"
          >
            <IconClose size={17} />
          </button>
        </div>

        <nav
          className="scrollbar-thin flex-1 overflow-y-auto px-3 py-4"
          aria-label={isEn ? "Mobile drawer navigation" : "快捷导航抽屉"}
        >
          {sections.map((section, sectionIndex) => (
            <div
              key={section.title}
              className={sectionIndex > 0 ? "mt-4 border-t border-line/60 pt-3" : ""}
            >
              <div className="px-2 pb-1.5 text-[11px] font-semibold uppercase tracking-wider text-ink-4">
                {section.title}
              </div>
              <div className="flex flex-col gap-1">
                {section.items.map((item) => {
                  const active = sidebarIsActive(item, pathname);
                  const Icon = item.icon;
                  return (
                    <Link
                      key={item.to}
                      to={item.to}
                      onClick={onClose}
                      aria-current={active ? "page" : undefined}
                      className={`flex h-10 items-center gap-2.5 rounded-control px-2.5 text-[13.5px] transition-colors ${
                        active
                          ? "bg-bg-sunk font-semibold text-accent"
                          : "font-medium text-ink-3 hover:bg-bg-sunk hover:text-ink"
                      }`}
                    >
                      <span className="flex w-5 justify-center text-accent">
                        <Icon size={17} />
                      </span>
                      <span>{item.label}</span>
                    </Link>
                  );
                })}
              </div>
            </div>
          ))}
        </nav>

        <div className="border-t border-line bg-surface/60 px-4 py-3.5">
          <div className="flex items-center justify-between gap-3">
            <span className="text-[13px] font-medium text-ink-3">
              {isEn ? "Theme Appearance" : "外观主题"}
            </span>
            <ThemeSwitch className="w-[112px]" />
          </div>
        </div>
      </aside>
    </div>
  );
}
