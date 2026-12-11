import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]


class ProductionCeilingTest(unittest.TestCase):
    def test_ceiling_counts_generated_and_untracked_but_not_tests(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            subprocess.run(["git", "init", "-q", directory], check=True)
            (root / "scripts").mkdir()
            shutil.copy(ROOT / "scripts/rebuild-metrics.sh", root / "scripts")
            (root / "scripts/production-lines-ceiling").write_text("3\n")
            (root / "scripts/test-lines-ceiling").write_text("20\n")
            (root / "main.go").write_text("package main\n")
            (root / "generated file.go").write_text("// Code generated. DO NOT EDIT.\npackage main\n")
            (root / "main_test.go").write_text("ignored\n" * 20)
            command = ["sh", "scripts/rebuild-metrics.sh", "--check"]
            result = subprocess.run(command, cwd=root, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("3 <= 3", result.stdout)
            self.assertIn("test Go lines: 20 <= 20", result.stdout)
            with (root / "main_test.go").open("a") as source:
                source.write("\n")
            result = subprocess.run(command, cwd=root, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("test Go lines: 21 exceeds ceiling 20", result.stderr)
            (root / "scripts/test-lines-ceiling").write_text("21\n")
            with (root / "main.go").open("a") as source:
                source.write("\n")
            result = subprocess.run(command, cwd=root, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("4 exceeds ceiling 3", result.stderr)
            (root / "scripts/production-lines-ceiling").write_text("not a number\n")
            result = subprocess.run(command, cwd=root, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("must contain one non-negative integer", result.stderr)


class MetricsReportTest(unittest.TestCase):
    def test_report_counts_source_forms_and_targets(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            subprocess.run(["git", "init", "-q", directory], check=True)
            for path in ("scripts", "internal/app", "internal/store/migrations", "internal/setup/assets", "bin"):
                (root / path).mkdir(parents=True)
            shutil.copy(ROOT / "scripts/rebuild-metrics.sh", root / "scripts")
            (root / "bin/go").write_text('#!/bin/sh\ncase "$*" in\n*--help) printf "commands:\\n  up  Start\\n  down Stop\\n";;\n*) printf "keys[1]:\\n    key: example\\n";;\nesac\n')
            (root / "bin/go").chmod(0o755)
            (root / "internal/app/lead_instructions.go").write_text('package app\n// "not words"\nconst rule = "hello\\nworld"\n')
            (root / "internal/setup/assets/lead-guidance.md").write_text("three more words\n")
            (root / "internal/store/migrations/001.sql").write_text('-- +goose Up\nCREATE TABLE first (id int);\nALTER TABLE first RENAME TO second;\nCREATE TABLE dropped (id int);\nDROP TABLE dropped;\n-- +goose Down\nCREATE TABLE excluded (id int);\n')
            (root / "source.go").write_text('''package example
axi.Failure("direct", "message", false)
completedPaneProofFailure("wrapped", "message", false)
Error{Code: "field"}
code := "assigned"
axi.Failure("direct", "duplicate", false)
store.Notice{Kind: "notice_one"}
store.Notice{
 Kind: "notice_two",
}
const leadMessageNoticeKind = "notice_three"
addNotice("notice_four", "message", map[string]any{"head_sha": head})
createNotice(ctx, db, project, task, "notice_five", "message", now)
noticeKind := map[string]string{"done": "notice_six"}[verb]
`INSERT INTO notices(project_id, kind, summary) VALUES(?, 'notice_seven', 'not_a_kind')`
`INSERT INTO notices(project_id, task_id, kind, summary)
 SELECT t.project_id, t.id, 'notice_eight', ?`
Decision{Kind: "not_a_notice"}
`SELECT * FROM decisions WHERE kind='not_a_notice'`
''')
            env = dict(os.environ, PATH=str(root / "bin") + os.pathsep + os.environ["PATH"], POSSE_HOME=str(root))
            result = subprocess.run(["sh", "scripts/rebuild-metrics.sh"], cwd=root, env=env, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            lines = result.stdout.splitlines()
            self.assertEqual(len(lines), 9)
            for expected in ("test_go_lines: 0 target <= 35000", "commands: 2 target <= 20", "config_keys: 1 target <= 30", "failure_codes: 4 target <= 60", "sql_tables: 3 target <= 15", "notice_kinds: 8 target <= 15", "lead_instruction_words: 5 target <= 1000"):
                self.assertIn(expected, lines)
            self.assertRegex(lines[0], r"^production_go_lines: [0-9]+ target <= 42000$")


if __name__ == "__main__":
    unittest.main()
