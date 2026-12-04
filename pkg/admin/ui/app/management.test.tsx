import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import NewPool from './pools/new/page';
import EditPool from './pools/edit/page';
import Instance from './instances/detail/page';

const { push } = vi.hoisted(() => ({ push: vi.fn() }));
vi.mock('next/navigation', () => ({
  useRouter: () => ({ push }),
  useSearchParams: () => new URLSearchParams('id=i-test&name=test-pool'),
}));
vi.mock('@/components/toast', () => ({ useToast: () => ({ toast: vi.fn() }) }));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  push.mockReset();
});

it.each([
  { Page: NewPool, method: 'POST' },
  { Page: EditPool, method: 'PUT' },
])('returns to pools after a successful $method', async ({ Page, method }) => {
  const fetch = vi.fn(async () => Response.json({ pool_name: 'test-pool' }));
  vi.stubGlobal('fetch', fetch);
  render(<Page />);
  const name = await screen.findByLabelText('Pool Name');
  fireEvent.change(name, { target: { value: 'test-pool' } });
  fireEvent.submit(name.closest('form')!);
  await waitFor(() => expect(push).toHaveBeenCalledWith('/'));
  expect(fetch).toHaveBeenCalledWith(
    method === 'POST' ? '/api/pools' : '/api/pools/test-pool',
    expect.objectContaining({ method }),
  );
});

it('returns to instances after confirmed termination', async () => {
  const fetch = vi.fn(async () =>
    Response.json({ instance_id: 'i-test', state: 'running' }),
  );
  vi.stubGlobal('fetch', fetch);
  render(<Instance />);
  fireEvent.click(await screen.findByRole('button', { name: 'Terminate' }));
  fireEvent.click(
    within(screen.getByRole('dialog')).getByRole('button', {
      name: 'Terminate',
    }),
  );
  await waitFor(() => expect(push).toHaveBeenCalledWith('/instances/'));
  expect(fetch).toHaveBeenCalledWith(
    '/api/instances/i-test',
    expect.objectContaining({ method: 'DELETE' }),
  );
});
