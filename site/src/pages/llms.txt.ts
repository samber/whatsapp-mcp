import type { APIRoute } from 'astro';
import { llmsText } from '../data/llms';

// Built from src/data/site.ts (src/data/llms.ts), the list the gate compares with internal/tools.
export const GET: APIRoute = () => new Response(llmsText(), { headers: { 'Content-Type': 'text/plain; charset=utf-8' } });
