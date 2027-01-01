// SPDX-License-Identifier: Apache-2.0
// Blocking-servlet-style Java twin of test/sample/svc.go: a fixed thread pool
// serves each request on a worker thread and calls downstream synchronously.
// Env: SVC_NAME, SVC_PORT, SVC_NEXT (csv urls), FORWARD_HEADER (false = drop the
// journey headers), DELAY_MS. X-App-Req is always forwarded (test identity).
// Compiled at image build (javac) and run as a normal class, so bytecode agents see it.
import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpHandler;
import com.sun.net.httpserver.HttpServer;
import java.net.InetSocketAddress;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.List;
import java.util.concurrent.Executors;

public class Svc {
  static String env(String k, String d) { String v = System.getenv(k); return v == null || v.isEmpty() ? d : v; }

  public static void main(String[] a) throws Exception {
    String name = env("SVC_NAME", "svc");
    int port = Integer.parseInt(env("SVC_PORT", "8080"));
    String nextCsv = env("SVC_NEXT", "");
    boolean forward = !env("FORWARD_HEADER", "true").equalsIgnoreCase("false");
    long delay = Long.parseLong(env("DELAY_MS", "0"));
    List<String> hdrs = List.of("X-Correlation-Id", "X-Test-Id");
    // HTTP/1.1 only: the default client offers an h2c upgrade, which kubetape does not decode.
    HttpClient client = HttpClient.newBuilder().version(HttpClient.Version.HTTP_1_1)
        .connectTimeout(Duration.ofSeconds(5)).build();

    HttpServer srv = HttpServer.create(new InetSocketAddress(port), 0);
    srv.setExecutor(Executors.newFixedThreadPool(32));
    srv.createContext("/healthz", new Health());
    srv.createContext("/", new Work(client, name, nextCsv, forward, delay, hdrs));
    srv.start();
    System.out.println("[" + name + "] listening on :" + port + " next=" + nextCsv);
  }

  // Named classes, not lambdas: bytecode agents instrument HttpHandler implementations by
  // class, and a lambda's hidden class is not reliably matched.
  static class Health implements HttpHandler {
    public void handle(HttpExchange ex) throws java.io.IOException {
      byte[] b = "ok".getBytes(StandardCharsets.UTF_8);
      ex.sendResponseHeaders(200, b.length);
      ex.getResponseBody().write(b);
      ex.close();
    }
  }

  static class Work implements HttpHandler {
    final HttpClient client; final String name, nextCsv; final boolean forward; final long delay; final List<String> hdrs;
    Work(HttpClient c, String n, String next, boolean f, long d, List<String> h) {
      client = c; name = n; nextCsv = next; forward = f; delay = d; hdrs = h;
    }

    public void handle(HttpExchange ex) throws java.io.IOException {
      try {
        ex.getRequestBody().readAllBytes();
        for (String u : nextCsv.split(",")) {
          if (u.isBlank()) continue;
          HttpRequest.Builder rb = HttpRequest.newBuilder(URI.create(u.trim())).timeout(Duration.ofSeconds(5))
              .header("Content-Type", "application/json")
              .POST(HttpRequest.BodyPublishers.ofString("{\"from\":\"" + name + "\"}"));
          if (forward) for (String h : hdrs) { String v = ex.getRequestHeaders().getFirst(h); if (v != null) rb.header(h, v); }
          String app = ex.getRequestHeaders().getFirst("X-App-Req");
          if (app != null) rb.header("X-App-Req", app);
          client.send(rb.build(), HttpResponse.BodyHandlers.discarding());
        }
        if (delay > 0) Thread.sleep(delay);
        byte[] b = ("{\"service\":\"" + name + "\"}").getBytes(StandardCharsets.UTF_8);
        ex.getResponseHeaders().set("Content-Type", "application/json");
        ex.sendResponseHeaders(200, b.length);
        ex.getResponseBody().write(b);
      } catch (Exception e) {
        try { ex.sendResponseHeaders(502, -1); } catch (Exception ignored) { }
      } finally {
        ex.close();
      }
    }
  }
}
