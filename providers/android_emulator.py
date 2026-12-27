"""Ephemeral Android Emulator slots for Resource Broker on macOS."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import fcntl
import json
import os
from pathlib import Path
import platform
import re
import shutil
import socket
import subprocess
import sys
import time

from android_adb import Device
from android_images import Images


def write(path, data):
    tmp = path.with_suffix(".tmp")
    with tmp.open("w") as out:
        json.dump(data, out)
        out.flush()
        os.fsync(out.fileno())
    tmp.replace(path)


def disk_slots(root, reserve, per_slot):
    try:
        free = shutil.disk_usage(root).free
    except OSError:
        return 0
    return max(0, (free - reserve) // per_slot)


def normal_pressure():
    try:
        return subprocess.check_output(
            ["/usr/sbin/sysctl", "-n", "kern.memorystatus_vm_pressure_level"],
            timeout=.5, text=True).strip() == "1"
    except (OSError, subprocess.SubprocessError):
        return False


def image_group(flavor):
    if flavor in {"default", "google_apis", "google_apis_playstore", "google_apis_ps16k",
                  "google_apis_playstore_ps16k", "google_atd", "aosp_atd"}:
        return "mobile"
    if flavor in {"google_apis_tablet", "google_apis_playstore_tablet"}:
        return "tablet"
    if flavor in {"google-tv", "google-tv-ps16k", "android-tv"}:
        return "tv"
    if flavor.startswith("android-wear"):
        return "watch"
    if flavor == "android-desktop":
        return "desktop"
    return None


def model_groups(model):
    if model.startswith("wearos_"):
        return ("watch",)
    if model.startswith("tv_"):
        return ("tv",)
    if model.startswith("desktop_"):
        return ("desktop",)
    if (model.endswith("_tablet") or "(Tablet)" in model or
            model in {"pixel_c", "Nexus 7", "Nexus 7 2013", "Nexus 9", "Nexus 10"}):
        return ("mobile", "tablet")
    if (model.startswith(("pixel", "Nexus ", "foldable_")) or model.endswith("_phone") or
            model in {"Galaxy Nexus", "resizable", "Custom Smartphone"} or
            re.match(r"[0-9.]+in ", model)):
        return ("mobile",)
    return ()


def catalog(sdk, avds, abi, images_cache=None, free=0):
    # Only use a template's public hardware preset and system image. Never
    # copy its disk, snapshots, arbitrary config paths or launch options.
    images = {}
    for img in sorted((sdk / "system-images").glob("*/*/*/system.img"), reverse=True):
        target, flavor, arch = img.parts[-4:-1]
        if arch != abi or not re.fullmatch(r"android-[0-9.]+", target):
            continue
        if not re.fullmatch(r"[a-zA-Z0-9_-]+", flavor):
            continue
        images[img.parent.relative_to(sdk).as_posix()] = [target, flavor, arch]
    installed = {(*parts, "new"): None for parts in images.values()}
    managed = {}
    cached = images_cache.cached() if images_cache else set()
    if images_cache:
        for variant in images_cache.variants(installed, free, cached):
            managed["system-images/" + "/".join(variant[:3])] = variant
    options = {}
    for ini in sorted(avds.glob("*.ini")):
        try:
            path = Path(properties(ini)["path"])
            cfg = properties(path / "config.ini")
            package = cfg["image.sysdir.1"].strip("/")
            variant = managed.get(package)
            image = variant[:3] if variant else tuple(images[package])
            model = cfg["hw.device.name"]
            if re.fullmatch(r"[\w.-]{1,80}", model) and re.fullmatch(r"[\w.-]{1,80}", ini.stem):
                tags = (*image, "avd:" + ini.stem)
                options[(*tags, "on-demand") if variant else tags] = model
        except (OSError, KeyError, ValueError):
            continue
    options.update(installed)
    options.update(dict.fromkeys(managed.values()))
    # Keep a template selectable after expiry without triggering a download
    # for a generic request when another local image is available.
    result = {}
    for tags, model in options.items():
        group = image_group(tags[1]) if tags[3] == "new" else None
        if group:
            tags = (*tags, group)
        if "on-demand" not in tags or tags[:3] in cached:
            tags = (*tags, "local")
        result[tags] = model
    return dict(sorted(result.items(), key=lambda item: "local" not in item[0]))


def properties(path):
    return dict((key.strip(), value.strip()) for key, _, value in
                (line.partition("=") for line in path.read_text().splitlines()))


def port():
    for number in range(5554, 5683, 2):
        try:
            with socket.socket() as console, socket.socket() as adb:
                console.bind(("127.0.0.1", number))
                adb.bind(("127.0.0.1", number + 1))
                return number
        except OSError:
            continue
    raise OSError("no port pair")


def process_usage(pid):
    """macOS rusage_info_v0, paired start time and footprint in one call."""
    import ctypes

    class Usage(ctypes.Structure):
        _fields_ = [("uuid", ctypes.c_uint8 * 16), ("unused", ctypes.c_uint64 * 7),
                    ("footprint", ctypes.c_uint64), ("start", ctypes.c_uint64),
                    ("exit", ctypes.c_uint64)]

    usage = Usage()
    if (ctypes.CDLL(None).proc_pid_rusage(pid, 0, ctypes.byref(usage)) != 0
            or not usage.start or usage.exit):
        raise ValueError()
    return usage


def memory(directory, forecast):
    # Never infer death from a missing process, ADB connection, or sample.
    try:
        identity = json.loads((directory / "process.json").read_text())
        result = {"node": "local", "run-id": directory.name, "at-ms": time.time_ns() // 1_000_000}
        if (directory / "done").exists():
            return dict(result, stopped=True)
        usage = process_usage(identity["pid"])
        if usage.start == identity["start"] and usage.footprint:
            result["local-footprint-bytes"] = usage.footprint
            result["local-forecast-bytes"] = forecast
        return result
    except (OSError, ValueError, ImportError, AttributeError, KeyError, TypeError, OverflowError):
        return None


def supervise(directory, lock, command):
    # The inherited lock spans even the interval before the child starts.
    # Only this parent signals its own unreaped child. Never kill by serial.
    directory.joinpath("started").touch()
    try:
        proc = subprocess.Popen(command)
    except OSError:
        directory.joinpath("done").touch()
        raise
    try:
        # At this point the direct child has not been reaped. The private
        # identity survives a driver restart and is never used for signalling.
        usage = process_usage(proc.pid)
        write(directory / "process.json", dict(pid=proc.pid, start=usage.start))
    except (OSError, ValueError, ImportError, AttributeError):
        pass
    while proc.poll() is None:
        if directory.joinpath("stop").exists():
            proc.terminate()
            try:
                proc.wait(timeout=12)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
            break
        time.sleep(.2)
    directory.joinpath("done").touch()
    os.close(lock)


class Pool:
    def __init__(self, root, sdk, avds, ram, budget, overhead, timeout, reserve, per_slot):
        self.root, self.sdk, self.avds = root, sdk, avds
        self.ram, self.timeout = ram, timeout
        self.forecast = (ram + overhead) << 20
        if reserve < 0 or per_slot <= 0:
            raise ValueError("invalid disk budget")
        self.reserve, self.per_slot = reserve << 20, per_slot << 20
        self.adb = str(sdk / "platform-tools/adb")
        self.emulator = str(sdk / "emulator/emulator")
        self.manager = str(sdk / "cmdline-tools/latest/bin/avdmanager")
        self.slots = ["vm-" + str(i) for i in range(budget // (ram + overhead))]
        if not 1 <= len(self.slots) <= 64 or ram < 1536 or overhead < 0 or timeout <= 0:
            raise ValueError("invalid emulator budget")
        self.abi = {"arm64": "arm64-v8a", "x86_64": "x86_64"}[platform.machine()]
        self.children = []
        self.images = None
        self.models = {}
        self.refresh_models = 0

    def choices(self, variants):
        if not variants:
            return {}
        if time.monotonic() >= self.refresh_models:
            self.refresh_models = time.monotonic() + 30
            self.models = {}
            try:
                output = subprocess.check_output(
                    [self.manager, "list", "device", "-c"], text=True, timeout=1.5,
                    stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                    env=dict(os.environ, ANDROID_HOME=str(self.sdk), ANDROID_SDK_ROOT=str(self.sdk)))
            except (OSError, ValueError, subprocess.SubprocessError):
                return {}
            for model in sorted(set(output.splitlines())):
                if re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_ .()-]{0,99}", model):
                    for key in model_groups(model):
                        self.models.setdefault(key, []).append("model:" + model)
            self.refresh_models = time.monotonic() + 600
        return {key: values[:128] for key, values in self.models.items()
                if any(key in tags for tags in variants)}

    def records(self):
        return {p.stem: json.loads(p.read_text()) for p in self.root.glob("vm-*.json")}

    def spare(self, records):
        return shutil.disk_usage(self.root).free - self.reserve - (1 + len(records)) * self.per_slot

    def options(self, records):
        if not all(os.access(x, os.X_OK) for x in (self.adb, self.emulator, self.manager)):
            return {}
        try:
            return catalog(self.sdk, self.avds, self.abi, self.images, self.spare(records))
        except OSError:
            return catalog(self.sdk, self.avds, self.abi)

    def inspect(self, record):
        item = self.inspect_device(record)
        sample = memory(self.root / record["generation"], self.forecast)
        if sample:
            item.update(memory=sample, generation=record["generation"])
        return item

    def inspect_device(self, record):
        item = dict(id=record["id"], type="android", tags=["emulator", *record["variant"]],
                    instance=record["instance"], state="unavailable")
        directory = self.root / record["generation"]
        if (directory / "done").exists() or (directory / "stop").exists():
            return item
        serial = record["serial"]
        try:
            name = subprocess.check_output([self.adb, "-s", serial, "emu", "avd", "name"],
                                           timeout=.5, text=True).splitlines()
            if not name or name[0].strip() != record["name"]:
                return item
            instance, transport = Device(self.root, serial, self.adb, []).inspect()
        except (ValueError, OSError, subprocess.SubprocessError):
            return item
        if record.get("boot", instance) == instance:
            item.update(state="busy", generation=record["generation"], instance=instance,
                        connection=dict(address=serial, ANDROID_SERIAL=serial, transport_id=transport))
        return item

    def capacity(self):
        # Leave room for further writes by each running guest too.
        return min(len(self.slots), disk_slots(self.root, self.reserve, self.per_slot))

    def reap(self, records):
        # Only resume a verified release. Never infer ownership from age,
        # missing ADB transports or a PID. A live generation is off limits.
        held = {record["generation"] for record in records.values()}
        for path in self.root.glob(".retired-gen_*"):
            generation = path.name.removeprefix(".retired-")
            if (re.fullmatch(r"gen_[0-9a-f]{32}", generation) and
                    generation not in held and path.is_dir() and not path.is_symlink()):
                try:
                    shutil.rmtree(path)
                except OSError:
                    pass  # Retry at next discovery. Volume usage still counts.

    def inventory(self):
        records = self.records()
        self.reap(records)
        if self.images:
            try:
                self.images.collect(records)
            except OSError:
                pass
        variants = list(self.options(records))[:128]
        free = self.capacity() - len(records)
        # Keep SDK discovery and ADB probes within the same list deadline.
        with ThreadPoolExecutor() as threads:
            inspections = threads.map(self.inspect, records.values())
            choices = self.choices(variants) if free > 0 else {}
            items = list(inspections)
        if not normal_pressure():
            free = 0
        for slot in self.slots:
            if slot in records:
                continue
            item = dict(id=slot, type="android", tags=["emulator"], state="unavailable",
                        instance=slot)
            if variants and free > 0:
                item.update(state="cold", variants=variants, choices=choices,
                            memory={"node": "local", "local-forecast-bytes": self.forecast})
                free -= 1
            items.append(item)
        return dict(resources=items)

    def prepare(self, params, records):
        slot, generation = params["id"], params["generation"]
        variant = tuple(params["variant"])
        if slot in records:
            record = records[slot]
            if record["generation"] != generation or tuple(record["variant"]) != variant:
                raise ValueError()
            return self.inspect(record)
        if (params["instance"] != slot or slot not in self.slots or
                len(records) >= self.capacity() or not normal_pressure()):
            raise ValueError()
        options = self.options(records)
        base = variant[:-1] if variant and variant[-1].startswith("model:") else variant
        # A concurrent lease may have populated the cache since the offer.
        if base not in options and (*base, "local") in options:
            base = (*base, "local")
        model = options[base]
        if variant[-1].startswith("model:"):
            if not any(variant[-1] in values for values in self.choices([base]).values()):
                raise ValueError()
            model = variant[-1][len("model:"):]
        number = port()
        name = "broker_" + generation
        record = dict(id=slot, generation=generation, instance=slot, name=name,
                      serial="emulator-" + str(number), variant=variant)
        path = self.root / (slot + ".json")
        write(path, record)
        directory = self.root / generation
        directory.mkdir(mode=0o700)
        sdk = self.sdk
        if "on-demand" in variant:
            sdk = self.images.ensure(variant[:3], self.spare(records))
            if len(records) >= self.capacity() or not normal_pressure():
                raise ValueError()
        env = dict(os.environ, ANDROID_AVD_HOME=str(directory), ANDROID_HOME=str(sdk),
                   ANDROID_SDK_ROOT=str(sdk))
        package = ";".join(["system-images", *variant[:3]])
        command = [str(sdk / "cmdline-tools/latest/bin/avdmanager"), "create", "avd", "-n", name, "-k", package]
        if model:
            command.extend(["-d", model])
        subprocess.run(command, env=env, input=b"no\n", stdout=subprocess.DEVNULL,
                       check=True, timeout=40)
        if len(records) >= self.capacity() or not normal_pressure():
            raise ValueError()
        with (directory / "lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            child = subprocess.Popen(
                [sys.executable, __file__, "supervise", str(directory), str(lock.fileno()),
                 self.emulator, "-avd", name, "-port", str(number), "-memory", str(self.ram),
                 "-no-window", "-no-audio", "-no-snapshot", "-no-boot-anim"],
                start_new_session=True, pass_fds=(lock.fileno(),), env=env,
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            self.children.append(child)
        deadline = time.monotonic() + self.timeout
        while child.poll() is None and time.monotonic() < deadline:
            item = self.inspect(record)
            if item["state"] == "busy":
                record["boot"] = item["instance"]
                write(path, record)
                return item
            time.sleep(.5)
        raise ValueError()

    def release(self, params, records):
        slot, generation = params["id"], params["generation"]
        result = dict(generation=generation, clean=True)
        record = records.get(slot)
        if record and record["generation"] == generation:
            if params["instance"] not in (slot, record.get("boot")):
                raise ValueError()
            directory = self.root / generation
            retired = self.root / (".retired-" + generation)
            if directory.exists():
                (directory / "stop").touch()
                with (directory / "lock").open("a") as lock:
                    fcntl.flock(lock, fcntl.LOCK_EX)
                    if (directory / "started").exists() and not (directory / "done").exists():
                        raise ValueError()  # Uncertain ownership after supervisor failure.
                    sample = memory(directory, self.forecast)
                    if sample and sample.get("stopped"):
                        result["memory"] = sample
                    directory.rename(retired)
            if retired.exists():
                shutil.rmtree(retired)
            if self.images and "on-demand" in record["variant"]:
                for parts, folder, _ in self.images.entries():
                    if parts == tuple(record["variant"][:3]):
                        (folder / ".broker-image").touch()
            (self.root / (slot + ".json")).unlink()
        return result

    def handle(self, method, params):
        self.children = [p for p in self.children if p.poll() is None]
        if method == "initialize":
            return dict(protocol=1, types=["android"], operations=["list", "prepare", "release"])
        if method == "list":
            return self.inventory()
        if not re.fullmatch(r"gen_[0-9a-f]{32}", params["generation"]):
            raise ValueError()
        if method == "prepare":
            return self.prepare(params, self.records())
        if method == "release":
            return self.release(params, self.records())
        raise ValueError()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sdk", default=os.environ.get("ANDROID_HOME"))
    parser.add_argument("--avd-home", default=os.environ.get("ANDROID_AVD_HOME", "~/.android/avd"))
    parser.add_argument("--ram", type=int, default=2048)
    parser.add_argument("--overhead", type=int, default=2048)
    parser.add_argument("--budget", type=int, default=4096)
    parser.add_argument("--disk-reserve-mib", type=int, default=10240)
    parser.add_argument("--disk-per-slot-mib", type=int, default=4096)
    parser.add_argument("--android", help="enable on-demand images with this Android CLI")
    parser.add_argument("--image-days", type=int, default=30)
    parser.add_argument("--image-space-mib", type=int, default=16384)
    parser.add_argument("--timeout", type=int, default=120)
    args = parser.parse_args()
    pool = Pool(Path(os.environ["BROKER_PROVIDER_DIR"]), Path(args.sdk).resolve(),
                Path(args.avd_home).expanduser(), args.ram, args.budget, args.overhead, args.timeout,
                args.disk_reserve_mib, args.disk_per_slot_mib)
    if args.android:
        pool.images = Images(pool.root, pool.sdk, pool.abi, args.android,
                             args.image_days, args.image_space_mib)
    for line in sys.stdin:
        reply = dict(jsonrpc="2.0", id=None)
        try:
            request = json.loads(line)
            reply["id"] = request["id"]
            reply["result"] = pool.handle(request["method"], request["params"])
        except (KeyError, OSError, TypeError, ValueError, subprocess.SubprocessError):
            reply["error"] = dict(code=-32000, message="Android emulator unavailable")
        print(json.dumps(reply), flush=True)


if __name__ == "__main__":
    if sys.argv[1:2] == ["supervise"]:
        supervise(Path(sys.argv[2]), int(sys.argv[3]), sys.argv[4:])
    else:
        main()
