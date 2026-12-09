import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { AppShell } from "./app-shell";

describe("AppShell", () => {
  it("renders the header, nav entries and children", () => {
    render(<AppShell>content</AppShell>);
    expect(screen.getByRole("banner")).toHaveTextContent("Chokepoint");
    expect(screen.getByRole("link", { name: "Traffic" })).toBeInTheDocument();
    for (const name of ["Rules", "Captures", "Load"]) {
      expect(screen.queryByRole("link", { name })).not.toBeInTheDocument();
      expect(screen.getByText(name)).toHaveAttribute("aria-disabled", "true");
    }
    expect(screen.getByText("content")).toBeInTheDocument();
  });
});
