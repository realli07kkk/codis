#!/usr/bin/env python3

import subprocess
import time
import os


class Process:

    def __init__(self, command, logfile=None):
        self.command = command
        if logfile is not None:
            self.logfile = open(logfile, "wb+")
        try:
            args = self.command.split()
            if args[0] == "codis-server":
                # 示例固定使用仓库构建产物，避免 PATH 中遗留的旧版同名程序。
                args[0] = os.path.join(os.path.dirname(os.path.abspath(__file__)), "../bin/codis-server")
                version = subprocess.check_output([args[0], "--version"], text=True, timeout=5)
                if version.split()[:3] != ["Valkey", "server", "v=9.2.1"]:
                    raise RuntimeError("expected Valkey 9.2.1, run make codis-server")
            self.proc = subprocess.Popen(args, stderr=subprocess.STDOUT, stdout=self.logfile)
        except Exception:
            print("run command failed: {}".format(self.command))
            raise

    def is_running(self):
        try:
            self.proc.wait(0)
        except Exception:
            pass
        return self.proc.returncode is None

    def kill(self):
        if self.is_running():
            self.proc.kill()
        if self.logfile is not None:
            self.logfile.close()

    def wait(self):
        self.proc.wait()

    def get_pid(self):
        return self.proc.pid


def kill_all(children=[]):
    for p in children:
        p.kill()


def check_alive(children=[], seconds=0):
    if seconds != 0:
        time.sleep(seconds)
    for p in children:
        if not p.is_running():
            message = "process lost - {}".format(p.command)
            raise Exception(message)


def do_command(command):
    return subprocess.call(command.split())


if __name__ != "__main__":
    os.environ["PATH"] += os.pathsep + os.getcwd()
    os.environ["PATH"] += os.pathsep + os.path.abspath(os.path.join(os.getcwd(), "../bin"))

