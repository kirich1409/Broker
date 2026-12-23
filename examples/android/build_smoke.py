"""Build two small test-only APKs offline in an empty working directory."""
from pathlib import Path
import os
import subprocess
import tempfile
import zipfile

sdk = Path(os.environ.get("ANDROID_HOME") or os.environ["ANDROID_SDK_ROOT"])
tools = sdk / "build-tools" / os.environ.get("BUILD_TOOLS", "36.0.0")
android = sdk / "platforms" / "android-36" / "android.jar"
base = "dev.resourcebroker.smoke"
out = Path.cwd()


def run(*args):
    subprocess.run(args, check=True, stdout=subprocess.DEVNULL)


def apk(tmp, stem, package, java, fields):
    source = tmp / (stem + ".java")
    source.write_text(f"package {package};\n" + java)
    manifest = tmp / "AndroidManifest.xml"
    manifest.write_text(f"""
    <manifest xmlns:android="http://schemas.android.com/apk/res/android"
         package="{package}" android:versionCode="1">
      <uses-sdk android:minSdkVersion="26" android:targetSdkVersion="35"/>
      <application android:testOnly="true" android:allowBackup="false"
                   android:label="Broker smoke test"/>
      {fields}
    </manifest>""")
    raw = tmp / (stem + "-base.apk")
    aligned = tmp / (stem + "-aligned.apk")
    dex = tmp / stem
    dex.mkdir()
    run(tools / "aapt2", "link", "-o", raw, "-I", android, "--manifest", manifest)
    run("javac", "-source", "8", "-target", "8", "-Xlint:-options",
        "-bootclasspath", android, "-d", tmp, source)
    run(tools / "d8", "--min-api", "26", "--lib", android, "--output", dex,
        tmp / package.replace(".", "/") / (stem + ".class"))
    with zipfile.ZipFile(raw, "a") as z:
        z.write(dex / "classes.dex", "classes.dex")
    run(tools / "zipalign", "4", raw, aligned)
    run(tools / "apksigner", "sign", "--ks", tmp / "temporary.p12",
        "--ks-pass", "pass:local-smoke", "--out", out / (stem + ".apk"), aligned)
    run(tools / "apksigner", "verify", out / (stem + ".apk"))
    print(f"{stem}.apk verified")


with tempfile.TemporaryDirectory() as work:
    tmp = Path(work)
    run("keytool", "-genkeypair", "-alias", "smoke", "-keystore", tmp / "temporary.p12",
        "-storepass", "local-smoke", "-keyalg", "RSA", "-keysize", "2048",
        "-validity", "2", "-dname", "CN=Local Resource Broker Test")
    apk(tmp, "App", base, "public class App extends android.app.Application {}", "")
    apk(tmp, "Probe", base + ".test", """
public class Probe extends android.app.Instrumentation {
  public void onCreate(android.os.Bundle args) {
    super.onCreate(args);
    start();
  }
  public void onStart() {
    android.content.SharedPreferences prefs =
        getTargetContext().getSharedPreferences("broker", 0);
    int visits = prefs.getInt("visits", 0) + 1;
    boolean ok = prefs.edit().putInt("visits", visits).commit();
    android.os.Bundle result = new android.os.Bundle();
    result.putString("visits", String.valueOf(visits));
    finish(ok ? -1 : 0, result);
  }
}
""", f'<instrumentation android:name=".Probe" android:targetPackage="{base}"/>')
