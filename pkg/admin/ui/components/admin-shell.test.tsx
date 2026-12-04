import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import AdminShell from './admin-shell';
vi.mock('next/navigation', () => ({ usePathname: () => '/jobs/' }));
vi.mock('./usage-panel', () => ({ default: () => <p>Usage chart content</p> }));
vi.mock('./logout-button', () => ({ default: () => <button>Log out</button> }));
vi.mock('./dark-mode-toggle', () => ({
  default: () => <button>Theme</button>,
}));
afterEach(cleanup);
it('marks the active section and opens a dismissible usage drawer', () => {
  HTMLDialogElement.prototype.showModal = function () {
    this.setAttribute('open', '');
  };
  HTMLDialogElement.prototype.close = function () {
    this.removeAttribute('open');
  };
  render(
    <AdminShell>
      <h1>Job list</h1>
    </AdminShell>,
  );
  expect(
    screen.getByRole('link', { name: 'Jobs' }).getAttribute('aria-current'),
  ).toBe('page');
  fireEvent.click(screen.getByRole('button', { name: 'Usage over time' }));
  expect(screen.getByRole('dialog').hasAttribute('open')).toBe(true);
  expect(screen.getByText('Usage chart content')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Close usage' }));
  expect(screen.queryByText('Usage chart content')).toBe(null);
});
