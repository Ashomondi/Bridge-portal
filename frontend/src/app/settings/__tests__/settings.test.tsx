import type { ComponentProps } from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import SettingsPage from '../page';

const nav = vi.hoisted(() => ({ push: vi.fn(), replace: vi.fn() }));

vi.mock('next/navigation', () => ({
  useRouter: () => ({ push: nav.push, replace: nav.replace }),
  usePathname: () => '/settings',
}));

vi.mock('next/link', () => ({
  default: ({ href, children, ...props }: ComponentProps<'a'>) => (
    <a href={typeof href === 'string' ? href : '#'} {...props}>
      {children}
    </a>
  ),
}));

describe('SettingsPage', () => {
  beforeEach(() => {
    sessionStorage.clear();
    nav.push.mockReset();
    nav.replace.mockReset();
    sessionStorage.setItem('auth_token', 'token-123');
    sessionStorage.setItem(
      'auth_expires_at',
      new Date(Date.now() + 3_600_000).toISOString(),
    );
    sessionStorage.setItem(
      'auth_user',
      JSON.stringify({
        id: 'user-1',
        full_name: 'Grace Mwangi',
        phone_number: '+254712345678',
      }),
    );
    sessionStorage.setItem(
      'auth_membership',
      JSON.stringify({
        id: 'membership-teacher',
        school_id: 'school-1',
        school_name: 'Lakeview Secondary',
        role: 'teacher',
        badges: [],
      }),
    );
  });

  it('renders the signed-in account instead of a demo banner', () => {
    render(<SettingsPage />);

    expect(screen.getAllByText('Grace Mwangi').length).toBeGreaterThan(0);
    expect(screen.getByText('Lakeview Secondary')).toBeInTheDocument();
    expect(screen.getByText('+254 7•• ••• 678')).toBeInTheDocument();
    expect(screen.queryByText(/Demo environment/i)).not.toBeInTheDocument();
  });

  it('links to the role switcher from settings', () => {
    render(<SettingsPage />);

    expect(
      screen.getByRole('link', { name: 'Choose another role' }),
    ).toHaveAttribute('href', '/select-role');
  });

  it('clears the stored session on sign out', async () => {
    const user = userEvent.setup();
    render(<SettingsPage />);

    await user.click(screen.getByRole('button', { name: 'Sign out' }));

    expect(sessionStorage.getItem('auth_user')).toBeNull();
    expect(sessionStorage.getItem('auth_membership')).toBeNull();
    expect(nav.push).toHaveBeenCalledWith('/login');
  });

  it('redirects unauthenticated visitors to login', async () => {
    sessionStorage.clear();
    render(<SettingsPage />);

    await waitFor(() => expect(nav.replace).toHaveBeenCalledWith('/login'));
    expect(screen.queryByText('This device • Active session')).not.toBeInTheDocument();
  });

  it('redirects expired sessions to login and clears the stored auth', async () => {
    sessionStorage.setItem('auth_expires_at', new Date(Date.now() - 1000).toISOString());
    render(<SettingsPage />);

    await waitFor(() => expect(nav.replace).toHaveBeenCalledWith('/login'));
    expect(sessionStorage.getItem('auth_token')).toBeNull();
    expect(sessionStorage.getItem('auth_user')).toBeNull();
  });

  it('validates the new phone number before requesting a change', async () => {
    const user = userEvent.setup();
    render(<SettingsPage />);

    await user.click(screen.getByRole('button', { name: /Change number/ }));
    await user.type(screen.getByLabelText('New mobile number'), '123');
    await user.click(screen.getByRole('button', { name: /Send code/ }));

    expect(screen.getByRole('alert')).toHaveTextContent(
      'Enter a valid Kenyan mobile number, for example 712 345 678.',
    );

    await user.clear(screen.getByLabelText('New mobile number'));
    await user.type(screen.getByLabelText('New mobile number'), '712345678');
    await user.click(screen.getByRole('button', { name: /Send code/ }));

    expect(screen.getByRole('alert')).toHaveTextContent(
      'Phone-change verification is not connected to the backend yet.',
    );
  });
});
