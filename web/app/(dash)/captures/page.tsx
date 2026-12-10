import { Suspense } from "react";
import { CaptureExplorer } from "@/components/captures/explorer";

export const metadata = { title: "Captures" };

export default function CapturesPage() {
  return (
    <Suspense>
      <CaptureExplorer />
    </Suspense>
  );
}
