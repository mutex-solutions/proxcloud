import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.net.InetSocketAddress;

public class Main {
    static final byte[] REPLY = "buildpacks-java v1\n".getBytes();

    public static void main(String[] args) throws IOException {
        var address = new InetSocketAddress("0.0.0.0", Integer.parseInt(System.getenv("PORT")));
        var server = HttpServer.create(address, 0);
        server.createContext("/", request -> {
            request.sendResponseHeaders(200, REPLY.length);
            try (var body = request.getResponseBody()) {
                body.write(REPLY);
            }
        });
        server.start();
    }
}
