'use client';

import { ReactNode, useEffect, useRef, useState } from 'react';
import { usePathname } from 'next/navigation';
import DarkModeToggle from './dark-mode-toggle';
import LogoutButton from './logout-button';
import UsagePanel from './usage-panel';

const sections = [
  {
    name: 'Pools',
    path: '/',
    icon: 'M3 4h7v7H3z M14 4h7v7h-7z M3 15h7v6H3z M14 15h7v6h-7z',
  },
  {
    name: 'Jobs',
    path: '/jobs/',
    icon: 'M8 3h8v4H8z M6 5H4v16h16V5h-2 M8 12h8 M8 16h5',
  },
  {
    name: 'Instances',
    path: '/instances/',
    icon: 'M4 3h16v7H4z M4 14h16v7H4z M7 6h1 M7 17h1',
  },
  {
    name: 'Queues',
    path: '/queues/',
    icon: 'M5 6h15 M5 12h15 M5 18h15 M2 6h.1 M2 12h.1 M2 18h.1',
  },
  { name: 'Metrics', path: '/metrics/', icon: 'M3 18l5-8 4 4 5-10 4 4' },
  {
    name: 'Cost',
    path: '/cost/',
    icon: 'M12 2v20 M17 6H9a4 4 0 000 8h6a4 4 0 000-8',
  },
  { name: 'Circuit', path: '/circuit/', icon: 'M2 12h4l3-8 6 16 3-8h4' },
  {
    name: 'Audit',
    path: '/audit/',
    icon: 'M5 3h14v18H5z M8 7h8 M8 11h8 M8 15h5',
  },
];

export default function AdminShell({ children }: { children: ReactNode }) {
  const path = (usePathname() || '/').replace(/^\/admin(?=\/|$)/, '') || '/';
  const [menu, setMenu] = useState(false);
  const [usage, setUsage] = useState(false);
  const dialog = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    if (usage) dialog.current?.showModal();
    else dialog.current?.close();
  }, [usage]);
  const active =
    sections.find((section) =>
      section.path === '/'
        ? path === '/' || path.startsWith('/pools')
        : path.startsWith(section.path.replace(/\/$/, '')),
    )?.name ?? 'Console';
  return (
    <div className="admin-shell">
      <a href="#main-content" className="skip-link">
        Skip to content
      </a>
      <aside className={`admin-sidebar ${menu ? 'is-open' : ''}`}>
        <a className="brand" href="/admin/">
          <span className="brand-symbol">
            r<span>f</span>
          </span>
          <span>
            runs-fleet<small>CONTROL PLANE</small>
          </span>
        </a>
        <div className="sidebar-caption">WORKSPACE</div>
        <nav aria-label="Admin navigation" className="space-y-1">
          {sections.map((section) => (
            <a
              key={section.name}
              href={`/admin${section.path}`}
              aria-current={active === section.name ? 'page' : undefined}
              className={`sidebar-link ${active === section.name ? 'selected' : ''}`}
              onClick={() => setMenu(false)}
            >
              <svg
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.5"
                strokeLinecap="round"
                strokeLinejoin="round"
                aria-hidden="true"
              >
                <path d={section.icon} />
              </svg>
              {section.name}
            </a>
          ))}
        </nav>
        <div className="sidebar-footer">
          <button
            aria-label="Usage over time"
            className="usage-trigger"
            onClick={() => {
              setUsage(true);
              setMenu(false);
            }}
          >
            <span aria-hidden="true">▥</span>
            <span>
              Usage over time<small>Capacity & active jobs</small>
            </span>
            <span aria-hidden="true">↗</span>
          </button>
          <p>Ephemeral runners · AWS</p>
        </div>
      </aside>
      {menu && (
        <button
          aria-label="Close navigation"
          className="mobile-backdrop"
          onClick={() => setMenu(false)}
        />
      )}
      <div className="admin-workspace">
        <header className="admin-header">
          <div className="flex items-center gap-3">
            <button
              aria-label="Toggle navigation"
              aria-expanded={menu}
              className="mobile-menu control-button"
              onClick={() => setMenu(!menu)}
            >
              ☰
            </button>
            <span className="text-gray-400">Workspace</span>
            <span className="text-gray-300">/</span>
            <span>{active}</span>
          </div>
          <div className="flex items-center gap-1">
            <LogoutButton />
            <DarkModeToggle />
          </div>
        </header>
        <main id="main-content" className="admin-main">
          {children}
        </main>
      </div>
      <dialog
        ref={dialog}
        className="usage-drawer"
        aria-labelledby="usage-title"
        onCancel={() => setUsage(false)}
        onClick={(event) => {
          if (event.target === event.currentTarget) {
            const rect = event.currentTarget.getBoundingClientRect();
            if (
              event.clientX < rect.left ||
              event.clientX > rect.right ||
              event.clientY < rect.top ||
              event.clientY > rect.bottom
            )
              setUsage(false);
          }
        }}
      >
        <div className="drawer-header">
          <h2 id="usage-title">Usage over time</h2>
          <button
            aria-label="Close usage"
            className="control-button"
            onClick={() => setUsage(false)}
          >
            ×
          </button>
        </div>
        {usage && (
          <div className="drawer-content">
            <UsagePanel />
          </div>
        )}
      </dialog>
    </div>
  );
}
