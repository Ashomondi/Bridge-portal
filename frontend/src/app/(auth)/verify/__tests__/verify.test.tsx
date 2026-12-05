import { act, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import VerifyPage from '../page';

const nav = vi.hoisted(() => ({
  push: vi.fn(),
  replace: vi.fn(),
}));

vi.mock('next/navigation', () => ({
  useRouter: () => ({ push: nav.push, replace: nav.replace }),
  usePathname: () => '/verify',
}));

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

async function flushPromises() {
  for (let i = 0; i < 5; i += 1) {
    await act(async () => {
      await Promise.resolve();
    });
  }
}

describe('VerifyPage cooldown and lockout handling', () => {
  beforeEach(() => {
    nav.push.mockReset();
    nav.replace.mockReset();
    sessionStorage.clear();
    sessionStorage.setItem(
      'pending_otp_challenge',
      JSON.stringify({ phone: '+254712345678', resend_at: Date.now() - 1000 }),
    );
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('uses the cooldown returned by the backend after resending', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse({ data: { message: 'OTP sent', cooldown_seconds: 42 } }),
      ),
    );
    const user = userEvent.setup();
    render(<VerifyPage />);

    await user.click(await screen.findByRole('button', { name: 'Resend code' }));

    expect(await screen.findByText(/Send a new code in/)).toHaveTextContent('0:42');
  });

  it('keeps counting down after a lockout response and hides resend', async () => {
    vi.useFakeTimers();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse(
          {
            error: {
              code: 'SENDER_BLOCKED',
              message: 'Too many requests. Try again later.',
              details: { retry_after_seconds: 120 },
            },
          },
          429,
        ),
      ),
    );
    render(<VerifyPage />);

    fireEvent.click(screen.getByRole('button', { name: 'Resend code' }));
    await flushPromises();

    expect(screen.getByRole('alert')).toHaveTextContent(
      'Too many requests. Try again later. Please wait 120 seconds.',
    );
    expect(screen.getByText(/Too many requests. Try again in/)).toHaveTextContent('2:00');
    expect(screen.queryByRole('button', { name: 'Resend code' })).not.toBeInTheDocument();

    act(() => {
      vi.advanceTimersByTime(2000);
    });

    expect(screen.getByText(/Too many requests. Try again in/)).toHaveTextContent('1:58');
    expect(screen.queryByRole('button', { name: 'Resend code' })).not.toBeInTheDocument();
  });
});
