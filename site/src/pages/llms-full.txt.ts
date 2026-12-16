import type { APIRoute } from 'astro';
import { llmsFullText } from '../data/llms';

// Every fact of the public pages in one plain-text file, for assistants that read a whole site at once.
export const GET: APIRoute = () => new Response(llmsFullText(), { headers: { 'Content-Type': 'text/plain; charset=utf-8' } });
