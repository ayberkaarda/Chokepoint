"use client";

import { createContext, useContext, type ReactNode } from "react";

// The proxy's data-plane address as the dashboard is configured with it
// (CHOKEPOINT_PROXY_URL), for commands the operator copies.
const ProxyUrl = createContext("http://localhost:8080");

export function ProxyUrlProvider({ value, children }: { value: string; children: ReactNode }) {
  return <ProxyUrl.Provider value={value}>{children}</ProxyUrl.Provider>;
}

export function useProxyUrl(): string {
  return useContext(ProxyUrl);
}
