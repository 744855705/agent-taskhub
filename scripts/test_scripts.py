#!/usr/bin/env python3
"""TaskHub 脚本自测：build-all.sh 交叉编译与 install.sh 干跑隔离。"""

from __future__ import annotations

import hashlib
import os
import pathlib
import subprocess
import tempfile
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[1]
BUILD_SCRIPT = REPO_ROOT / "scripts" / "build-all.sh"
INSTALL_SCRIPT = REPO_ROOT / "scripts" / "install.sh"
BINARIES = (
    "taskhub-linux-amd64",
    "taskhub-windows-amd64.exe",
    "taskhub-darwin-arm64",
    "taskhub-darwin-amd64",
)


def run_script(
    script: pathlib.Path,
    *args: str,
    env: dict[str, str] | None = None,
    timeout: int = 900,
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["bash", str(script), *args],
        cwd=str(REPO_ROOT),
        env=env,
        text=True,
        encoding="utf-8",
        errors="replace",
        capture_output=True,
        timeout=timeout,
        check=False,
    )


def verify_checksum_manifest(out_dir: pathlib.Path) -> None:
    """校验四个产物存在，且 SHA256SUMS.txt 与独立复算结果一致。"""
    manifest = out_dir / "SHA256SUMS.txt"
    if not manifest.is_file():
        raise AssertionError(f"missing checksum manifest: {manifest}")
    entries: dict[str, str] = {}
    for raw_line in manifest.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line:
            continue
        parts = line.split()
        if len(parts) != 2:
            raise AssertionError(f"malformed SHA256SUMS line: {raw_line!r}")
        digest, name = parts
        entries[name] = digest.lower()
    if set(entries) != set(BINARIES):
        raise AssertionError(f"unexpected manifest entries: {sorted(entries)}")
    for name in BINARIES:
        binary = out_dir / name
        if not binary.is_file():
            raise AssertionError(f"missing binary: {name}")
        actual = hashlib.sha256(binary.read_bytes()).hexdigest()
        if entries[name] != actual:
            raise AssertionError(f"checksum mismatch for {name}")


class BuildScriptTests(unittest.TestCase):
    def test_build_all_into_temp_output_dir(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-build-all-test-") as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            proc = run_script(BUILD_SCRIPT, "--out-dir", str(out_dir))
            self.assertEqual(
                proc.returncode,
                0,
                msg=f"build-all.sh failed\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}",
            )
            verify_checksum_manifest(out_dir)
            expected_magics = {
                "taskhub-linux-amd64": b"\x7fELF",
                "taskhub-windows-amd64.exe": b"MZ",
                "taskhub-darwin-arm64": b"\xcf\xfa\xed\xfe",
                "taskhub-darwin-amd64": b"\xcf\xfa\xed\xfe",
            }
            for name in BINARIES:
                binary = out_dir / name
                size = binary.stat().st_size
                self.assertGreater(size, 1_000_000, msg=f"{name} too small: {size}")
                with binary.open("rb") as handle:
                    magic = handle.read(4)
                self.assertTrue(
                    magic.startswith(expected_magics[name]),
                    msg=f"{name} unexpected binary magic: {magic!r}",
                )

    def test_checksum_verifier_rejects_tampered_manifest(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-checksum-bad-") as tmp:
            out_dir = pathlib.Path(tmp)
            for name in BINARIES:
                (out_dir / name).write_bytes(b"not-a-real-binary")
            lines = [f"{'0' * 64}  {name}" for name in BINARIES]
            (out_dir / "SHA256SUMS.txt").write_text(
                "\n".join(lines) + "\n", encoding="utf-8"
            )
            with self.assertRaises(AssertionError):
                verify_checksum_manifest(out_dir)


class InstallScriptTests(unittest.TestCase):
    def test_install_dry_run_plans_without_touching_home(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-dryrun-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            fake_home.mkdir()
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(INSTALL_SCRIPT, "--dry-run", env=env, timeout=60)
            self.assertEqual(
                proc.returncode,
                0,
                msg=f"install.sh --dry-run failed\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}",
            )
            for expected in (
                "dsh plugin --profile web add",
                "dsh plugin --profile desktop add",
                "dsh.profile.bundles",
                "taskhub ui",
                "http://127.0.0.1:7420",
                ".gemini/config/plugins/plan-and-verify",
                "plugins/antigravity",
                ".dsh/skills/taskhub",
                "dsh-kit/skills/taskhub",
            ):
                self.assertIn(expected, proc.stdout)
            self.assertEqual(list(fake_home.iterdir()), [])

    def test_install_rejects_symlink_at_binary_path_without_changes(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-binsymlink-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            bin_dir = fake_home / ".local" / "bin"
            bin_dir.mkdir(parents=True)
            target_dir = pathlib.Path(tmp) / "target-dir"
            target_dir.mkdir()
            bin_link = bin_dir / "taskhub"
            bin_link.symlink_to(target_dir, target_is_directory=True)
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(INSTALL_SCRIPT, env=env, timeout=60)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("目录或软链", proc.stderr)
            self.assertTrue(bin_link.is_symlink())
            self.assertEqual(list(target_dir.iterdir()), [])

    def test_install_rejects_real_dir_at_dsh_skill_path_without_changes(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-skilldir-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            skill_dir = fake_home / ".dsh" / "skills" / "taskhub"
            skill_dir.mkdir(parents=True)
            sentinel = skill_dir / "keep.txt"
            sentinel.write_text("user-owned", encoding="utf-8")
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(INSTALL_SCRIPT, env=env, timeout=60)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("不是软链", proc.stderr)
            self.assertEqual(sentinel.read_text(encoding="utf-8"), "user-owned")
            self.assertFalse((fake_home / ".local" / "bin" / "taskhub").exists())

    def test_install_rejects_unknown_option_without_touching_home(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-bad-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            fake_home.mkdir()
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(INSTALL_SCRIPT, "--not-a-real-option", env=env, timeout=60)
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(list(fake_home.iterdir()), [])

    def test_install_dry_run_architects_lists_all_targets_without_touching_home(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-architects-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            fake_home.mkdir()
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(
                INSTALL_SCRIPT,
                "--dry-run",
                "--architects",
                "antigravity,claude-code,dsh,codex",
                env=env,
                timeout=60,
            )
            self.assertEqual(
                proc.returncode,
                0,
                msg=(
                    "install.sh --dry-run --architects failed\n"
                    f"STDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}"
                ),
            )
            for expected in (
                ".gemini/config/plugins/plan-and-verify",
                "plugins/antigravity",
                ".claude/skills/taskhub",
                ".codex/skills/taskhub",
                ".dsh/skills/taskhub",
                "architect-kit/core",
                "event_loop_mode=async_background_watch",
                "event_loop_mode=sync_watch_or_pending_actions",
                "~/.codex/config.toml",
            ):
                self.assertIn(expected, proc.stdout)
            self.assertEqual(list(fake_home.iterdir()), [])

    def test_install_dry_run_architects_all_with_codex_bridge(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-architects-all-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            fake_home.mkdir()
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(
                INSTALL_SCRIPT,
                "--dry-run",
                "--architects",
                "all",
                "--with-codex-bridge",
                env=env,
                timeout=60,
            )
            self.assertEqual(
                proc.returncode,
                0,
                msg=(
                    "install.sh --dry-run --architects all --with-codex-bridge failed\n"
                    f"STDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}"
                ),
            )
            self.assertIn("codex-taskhub-bridge", proc.stdout)
            self.assertIn(".gemini/config/plugins/plan-and-verify", proc.stdout)
            self.assertIn(".codex/skills/taskhub", proc.stdout)
            self.assertEqual(list(fake_home.iterdir()), [])

    def test_install_rejects_unsupported_architect_without_touching_home(self) -> None:
        for bad_list in ("opencode", "antigravity,opencode"):
            with self.subTest(architects=bad_list):
                with tempfile.TemporaryDirectory(prefix="taskhub-install-architects-bad-") as tmp:
                    fake_home = pathlib.Path(tmp) / "home"
                    fake_home.mkdir()
                    env = os.environ.copy()
                    env["HOME"] = str(fake_home)
                    proc = run_script(
                        INSTALL_SCRIPT,
                        "--architects",
                        bad_list,
                        env=env,
                        timeout=60,
                    )
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("不支持", proc.stderr)
                    self.assertEqual(list(fake_home.iterdir()), [])

    def test_install_rejects_empty_architects_list_without_touching_home(self) -> None:
        with tempfile.TemporaryDirectory(prefix="taskhub-install-architects-empty-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            fake_home.mkdir()
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            proc = run_script(INSTALL_SCRIPT, "--architects", "", env=env, timeout=60)
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(list(fake_home.iterdir()), [])

    def test_install_executors_script_installs_codex_bin_and_skills_without_architect_collision(self) -> None:
        exec_script = REPO_ROOT / "scripts" / "install-executors.sh"
        with tempfile.TemporaryDirectory(prefix="taskhub-install-executors-") as tmp:
            fake_home = pathlib.Path(tmp) / "home"
            fake_home.mkdir()
            env = os.environ.copy()
            env["HOME"] = str(fake_home)
            # Unsupported executor must fail without touching HOME.
            bad = run_script(exec_script, "--executors", "opencode", env=env, timeout=30)
            self.assertNotEqual(bad.returncode, 0)
            self.assertEqual(list(fake_home.iterdir()), [])

            # Real install of dsh,codex into isolated fake_home.
            ok = run_script(exec_script, "--executors", "dsh,codex", env=env, timeout=30)
            self.assertEqual(ok.returncode, 0, msg=f"STDOUT:\n{ok.stdout}\nSTDERR:\n{ok.stderr}")
            self.assertTrue((fake_home / ".local" / "bin" / "codex-taskhub-bridge").is_symlink())
            self.assertTrue((fake_home / ".codex" / "skills" / "taskhub-executor").is_symlink())
            self.assertTrue((fake_home / ".dsh" / "skills" / "taskhub").is_symlink())
            # Must NOT collide with architect skill path ~/.codex/skills/taskhub or ~/.dsh/skills/taskhub-architect.
            self.assertFalse((fake_home / ".codex" / "skills" / "taskhub").exists())
            self.assertFalse((fake_home / ".dsh" / "skills" / "taskhub-architect").exists())

    def test_windows_powershell_installers_parity(self) -> None:
        ps_install = (REPO_ROOT / "scripts" / "install.ps1").read_text(encoding="utf-8")
        ps_exec = (REPO_ROOT / "scripts" / "install-executors.ps1").read_text(encoding="utf-8")
        for token in ("-Architects", "-Executors", "-WithCodexBridge", "architect-kit\\adapters", "install-executors.ps1"):
            self.assertIn(token, ps_install)
        for token in ("codex-taskhub-bridge.cmd", ".codex\\skills\\taskhub-executor", ".dsh\\skills\\taskhub", "dsh", "codex"):
            self.assertIn(token, ps_exec)


if __name__ == "__main__":
    unittest.main(verbosity=2)
