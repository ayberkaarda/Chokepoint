import { Suspense } from "react";
import { LoadView } from "@/components/load/load-view";

export const metadata = { title: "Load runs" };

export default function LoadPage() {
  return (
    <Suspense>
      <LoadView />
    </Suspense>
  );
}
