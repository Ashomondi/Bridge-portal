'use client';

import { useEffect, useState } from 'react';
import Link from 'next/link';
import { usePathname } from 'next/navigation';
import { Bell, LayoutGrid, Settings as SettingsIcon, Users } from 'lucide-react';
import { isMembership, roleRoute } from '@/lib/auth';

const NAV_ITEMS = [
  { href: '/select-role', label: 'Roles', icon: Users },
  { href: '/notifications', label: 'Alerts', icon: Bell },
  { href: '/settings', label: 'Settings', icon: SettingsIcon },
];

function navClass(active: boolean): string {
  return `flex flex-col items-center gap-1 py-1 px-4 rounded-xl transition ${
    active ? 'text-[#008272] font-semibold' : 'hover:text-slate-800'
  }`;
}

function resolveHomeHref(): string {
  if (typeof window === 'undefined') return '/select-role';

  try {
    const current = sessionStorage.getItem('auth_membership');
    if (current) {
      const membership = JSON.parse(current);
      if (isMembership(membership)) {
        const route = roleRoute(membership.role);
        if (route) return route;
      }
    }

    const stored = sessionStorage.getItem('auth_memberships');
    if (stored) {
      const memberships = JSON.parse(stored);
      if (Array.isArray(memberships) && memberships.some(isMembership)) return '/select-role';
    }
  } catch {
    // Fall through to the signed-out route.
  }

  return '/login';
}

export default function BottomNav() {
  const pathname = usePathname();
  const [homeHref, setHomeHref] = useState('/select-role');

  useEffect(() => {
    setHomeHref(resolveHomeHref());
  }, []);

  return (
    <nav
      aria-label="Primary"
      className="w-full max-w-md bg-white border border-slate-200/90 rounded-2xl p-2 shadow-lg flex items-center justify-around text-xs font-medium text-slate-500 mb-2"
    >
      <Link
        href={homeHref}
        aria-current={pathname === homeHref ? 'page' : undefined}
        className={navClass(pathname === homeHref)}
      >
        <LayoutGrid className="w-5 h-5" />
        <span>Home</span>
      </Link>
      {NAV_ITEMS.map(({ href, label, icon: Icon }) => (
        <Link
          key={href}
          href={href}
          aria-current={pathname === href ? 'page' : undefined}
          className={navClass(pathname === href)}
        >
          <Icon className="w-5 h-5" />
          <span>{label}</span>
        </Link>
      ))}
    </nav>
  );
}
