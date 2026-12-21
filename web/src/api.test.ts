import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, completeSetup, setupStatus } from "./api";

// Every request path turns a failed response into an ApiError the same way:
// the server's {"error": "..."} message when the body has one, else
// "HTTP <status>". These tests pin that for the three places that fetch.

function respond(status: number, body?: unknown): Response {
  return new Response(body === undefined ? null : typeof body === "string" ? body : JSON.stringify(body), { status });
}

async function failure(p: Promise<unknown>): Promise<ApiError> {
  try {
    await p;
  } catch (e) {
    expect(e).toBeInstanceOf(ApiError);
    return e as ApiError;
  }
  throw new Error("expected the call to reject");
}

describe("api error handling", () => {
  const fetchMock = vi.fn();

  beforeEach(() => {
    fetchMock.mockReset();
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("localStorage", { getItem: () => "k", setItem: () => {}, removeItem: () => {} });
  });
  afterEach(() => vi.unstubAllGlobals());

  const calls: [string, () => Promise<unknown>][] = [
    ["req", () => api.items()],
    ["completeSetup", () => completeSetup("tok", { instance_name: "x", keys: [] })],
    ["uploadAttachments", () => api.uploadAttachments("id", [])],
  ];

  for (const [name, call] of calls) {
    it(`${name}: uses the server's error message`, async () => {
      fetchMock.mockResolvedValue(respond(409, { error: "version conflict" }));
      const e = await failure(call());
      expect(e.status).toBe(409);
      expect(e.message).toBe("version conflict");
    });

    it(`${name}: falls back to the status when the body is not JSON`, async () => {
      fetchMock.mockResolvedValue(respond(502, "<html>bad gateway</html>"));
      const e = await failure(call());
      expect(e.status).toBe(502);
      expect(e.message).toBe("HTTP 502");
    });

    it(`${name}: falls back to the status when the JSON has no error field`, async () => {
      fetchMock.mockResolvedValue(respond(500, { detail: "nope" }));
      const e = await failure(call());
      expect(e.message).toBe("HTTP 500");
    });
  }

  it("setupStatus reports only the status", async () => {
    fetchMock.mockResolvedValue(respond(503, { error: "starting" }));
    const e = await failure(setupStatus());
    expect(e.status).toBe(503);
    expect(e.message).toBe("HTTP 503");
  });

  it("req sends the key and returns the parsed body; 204 is undefined", async () => {
    fetchMock.mockResolvedValue(respond(200, [{ id: "1" }]));
    expect(await api.items({ project: "alpha" })).toEqual([{ id: "1" }]);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/items?project=alpha");
    expect(init.headers["X-API-Key"]).toBe("k");
    fetchMock.mockResolvedValue(respond(204));
    expect(await api.deleteItem("1")).toBeUndefined();
  });
});
