import { forwardAdmin } from "@/lib/server/forward";

export const dynamic = "force-dynamic";

type Ctx = { params: Promise<{ path: string[] }> };

async function handle(req: Request, ctx: Ctx): Promise<Response> {
  const { path } = await ctx.params;
  return forwardAdmin(req, path);
}

export const GET = handle;
export const PUT = handle;
export const POST = handle;
export const DELETE = handle;
