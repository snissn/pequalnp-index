const ORIGIN = "https://snissn.github.io/pequalnp-index";

export default {
  async fetch(request) {
    const inUrl = new URL(request.url);
    const targetUrl = ORIGIN + inUrl.pathname + inUrl.search;

    const isSegment = inUrl.pathname.endsWith(".log") || request.headers.has("Range");
    const headers = new Headers(request.headers);
    headers.delete("Host");
    if (isSegment) {
      headers.set("Accept-Encoding", "identity");
    }

    const upstream = await fetch(targetUrl, {
      method: request.method,
      headers,
      redirect: "follow",
    });

    const outHeaders = new Headers(upstream.headers);
    if (isSegment) {
      outHeaders.delete("Content-Encoding");
      outHeaders.set("Content-Type", "application/octet-stream");
    }
    outHeaders.set("Access-Control-Allow-Origin", "*");

    return new Response(upstream.body, {
      status: upstream.status,
      statusText: upstream.statusText,
      headers: outHeaders,
    });
  },
};
