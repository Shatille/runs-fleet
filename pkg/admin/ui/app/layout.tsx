import type { Metadata } from 'next';
import './globals.css';
import AuthWrapper from '@/components/auth-wrapper';
import AdminShell from '@/components/admin-shell';
import { ToastProvider } from '@/components/toast';
import { AuthConfigProvider } from '@/lib/use-auth-config';

export const metadata: Metadata = {
  title: 'runs-fleet Admin',
  description: 'Runner fleet operations, capacity, and job recovery',
};

export default function RootLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <html lang="en" suppressHydrationWarning>
      <head>
        <script dangerouslySetInnerHTML={{ __html: `
          (function() {
            var t = localStorage.getItem('theme');
            if (t === 'dark' || (!t && window.matchMedia('(prefers-color-scheme: dark)').matches)) {
              document.documentElement.classList.add('dark');
            }
          })();
        `}} />
      </head>
      <body className="bg-gray-50 dark:bg-gray-900 min-h-screen transition-colors">
        <AuthConfigProvider>
          <ToastProvider>
            <AuthWrapper><AdminShell>{children}</AdminShell></AuthWrapper>
          </ToastProvider>
        </AuthConfigProvider>
      </body>
    </html>
  );
}
