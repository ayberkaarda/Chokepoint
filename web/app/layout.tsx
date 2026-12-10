import type { Metadata } from "next";
import { Barlow, Barlow_Semi_Condensed, DM_Mono } from "next/font/google";
import type { ReactNode } from "react";
import "./globals.css";

// Fonts are downloaded at build time and served by this app (no runtime CDN).
const barlow = Barlow({
  subsets: ["latin"],
  weight: ["400", "500", "600"],
  variable: "--font-barlow",
  display: "swap",
});
const barlowSc = Barlow_Semi_Condensed({
  subsets: ["latin"],
  weight: ["600", "700"],
  variable: "--font-barlow-sc",
  display: "swap",
});
const dmMono = DM_Mono({
  subsets: ["latin"],
  weight: ["400", "500"],
  variable: "--font-dm-mono",
  display: "swap",
});

export const metadata: Metadata = {
  title: { default: "Chokepoint", template: "%s · Chokepoint" },
  description: "Gateway, interceptor and load studio dashboard",
  robots: { index: false, follow: false },
};

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en" className={`${barlow.variable} ${barlowSc.variable} ${dmMono.variable}`}>
      <body>{children}</body>
    </html>
  );
}
