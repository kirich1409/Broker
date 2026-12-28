// Local acceptance fixture. One service, two callers, two independent compilations.
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.net.StandardProtocolFamily;
import java.net.UnixDomainSocketAddress;
import java.nio.channels.Channels;
import java.nio.channels.ServerSocketChannel;
import java.nio.channels.SocketChannel;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.util.List;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CyclicBarrier;
import java.util.concurrent.Executors;
import javax.tools.JavaCompiler;
import javax.tools.ToolProvider;

public class MatrixCompiler {
    private static long micros() {
        var t = Instant.now();
        return t.getEpochSecond() * 1_000_000 + t.getNano() / 1000;
    }

    private static void serve() throws Exception {
        JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
        var clients = ConcurrentHashMap.<String>newKeySet();
        var both = new CyclicBarrier(2);
        try (var socket = ServerSocketChannel.open(StandardProtocolFamily.UNIX);
             var pool = Executors.newFixedThreadPool(2)) {
            socket.bind(UnixDomainSocketAddress.of("requests"));
            Files.createFile(Path.of("ready"));
            for (int i = 0; i < 2; i++) {
                var client = socket.accept();
                pool.submit(() -> {
                    try (client; var files = compiler.getStandardFileManager(null, null, null)) {
                        String who = new DataInputStream(Channels.newInputStream(client)).readUTF();
                        if (!Set.of("A", "B").contains(who) || !clients.add(who))
                            throw new IllegalStateException();
                        var units = files.getJavaFileObjects("Work" + who + ".java");
                        var task = compiler.getTask(null, files, null, List.of("-proc:none"), null, units);
                        both.await();
                        long start = micros();
                        if (!task.call()) throw new IllegalStateException();
                        long end = micros();
                        Files.writeString(Path.of(who + ".us"), start + " " + end);
                        var result = Class.forName("Work" + who).getMethod("value").invoke(null);
                        new DataOutputStream(Channels.newOutputStream(client)).writeLong((long)result);
                    }
                    return null;
                });
            }
        }
        Files.writeString(Path.of("proof"), clients.size() + "\n");
    }

    public static void main(String[] args) throws Exception {
        if (args[0].equals("serve")) {
            serve();
            return;
        }
        try (var client = SocketChannel.open(UnixDomainSocketAddress.of("../J/requests"))) {
            new DataOutputStream(Channels.newOutputStream(client)).writeUTF(args[0]);
            long result = new DataInputStream(Channels.newInputStream(client)).readLong();
            Files.writeString(Path.of("proof"), result + "\n");
        }
    }
}
