const ORIGIN = "https://snissn.github.io/pequalnp-index";

export default {
  async fetch(request) {
    const inUrl = new URL(request.url);
    const targetUrl = ORIGIN + inUrl.pathname + inUrl.search;

    const isSegment = inUrl.pathname.endsWith(".log") || request.headers.has("Range");
    const hasVersion = inUrl.searchParams.has("v");
    const headers = new Headers(request.headers);
    headers.delete("Host");
    if (isSegment) {
      // Prevent upstream gzip compression on byte-range .log segments.
      headers.set("Accept-Encoding", "identity");
    }

    const upstream = await fetch(targetUrl, {
      method: request.method,
      headers,
      redirect: "follow",
      cf: hasVersion ? undefined : { cacheTtl: 0, cacheEverything: false },
    });

    const outHeaders = new Headers(upstream.headers);
    if (isSegment) {
      outHeaders.delete("Content-Encoding");
      outHeaders.set("Content-Type", "application/octet-stream");
    }
    if (hasVersion) {
      outHeaders.set("Cache-Control", "public, max-age=31536000, immutable");
    } else {
      outHeaders.set("Cache-Control", "public, max-age=0, must-revalidate");
    }
    outHeaders.set("Access-Control-Allow-Origin", "*");

    return new Response(upstream.body, {
      status: upstream.status,
      statusText: upstream.statusText,
      headers: outHeaders,
    });
  },
};
