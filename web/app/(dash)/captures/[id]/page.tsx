import { notFound } from "next/navigation";
import { Suspense } from "react";
import { ReplayView } from "@/components/captures/replay-view";

export const metadata = { title: "Replay and diff" };

export default async function ReplayPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  if (!/^[0-9a-f]{16}$/.test(id)) notFound();
  return (
    <Suspense>
      <ReplayView id={id} />
    </Suspense>
  );
}
