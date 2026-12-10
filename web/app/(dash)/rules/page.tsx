import { Suspense } from "react";
import { RuleEditor } from "@/components/rules/rule-editor";

export const metadata = { title: "Rules" };

export default function RulesPage() {
  return (
    <Suspense>
      <RuleEditor />
    </Suspense>
  );
}
