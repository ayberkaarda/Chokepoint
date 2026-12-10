import { RouteScreen } from "@/components/routes/route-screen";
import { routeFromParam } from "@/lib/flow/route";

export async function generateMetadata({ params }: { params: Promise<{ route: string }> }) {
  const { route } = await params;
  return { title: routeFromParam(route) };
}

export default async function RoutePage({ params }: { params: Promise<{ route: string }> }) {
  const { route } = await params;
  return <RouteScreen route={routeFromParam(route)} />;
}
