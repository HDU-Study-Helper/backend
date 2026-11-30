//go:build ignore

package main

import (
 "context"
 "encoding/json"
 "fmt"
 "os"
 "path/filepath"
 "regexp"
 "time"

 "github.com/jackc/pgx/v5"
)

func main(){if err:=run();err!=nil{fmt.Fprintln(os.Stderr,err);os.Exit(1)}}
func run()error{
 const dir="../.build/learner-regression-20261115T052853Z-659520653"
 var manifest struct{Schema string `json:"target_schema"`}
 raw,e:=os.ReadFile(filepath.Join(dir,"manifest.json"));if e!=nil{return e};if e=json.Unmarshal(raw,&manifest);e!=nil{return e}
 if !regexp.MustCompile(`^learner_regression_[0-9]{8}_[0-9]{6}_[a-f0-9]{16}$`).MatchString(manifest.Schema){return fmt.Errorf("invalid isolated schema")}
 cfg,e:=pgx.ParseConfig(os.Getenv("DATABASE_URL"));if e!=nil{return fmt.Errorf("invalid database configuration")};cfg.RuntimeParams["search_path"]=manifest.Schema;cfg.RuntimeParams["default_transaction_read_only"]="on"
 ctx,cancel:=context.WithTimeout(context.Background(),20*time.Second);defer cancel();conn,e:=pgx.ConnectConfig(ctx,cfg);if e!=nil{return fmt.Errorf("audit database unavailable")};defer conn.Close(ctx)
 tx,e:=conn.BeginTx(ctx,pgx.TxOptions{IsoLevel:pgx.RepeatableRead,AccessMode:pgx.ReadOnly});if e!=nil{return e};defer tx.Rollback(ctx)
 const workflow="2a0497fc8ad13e208332d87a2f425b80"
 report:=map[string]any{"at":time.Now().UTC(),"schema":manifest.Schema,"read_only":true,"model_calls":0}
 var version,versions,commits,running,memories int
 if e=tx.QueryRow(ctx,`SELECT version FROM agent_workflows WHERE workflow_id=$1 AND status='active'`,workflow).Scan(&version);e!=nil{return e}
 if e=tx.QueryRow(ctx,`SELECT count(DISTINCT version) FROM agent_workflow_versions WHERE workflow_id=$1`,workflow).Scan(&versions);e!=nil{return e}
 if e=tx.QueryRow(ctx,`SELECT count(*) FROM learner_stage_commits WHERE receipt->>'workflow_id'=$1 AND receipt->>'status'='COMMITTED'`,workflow).Scan(&commits);e!=nil{return e}
 if e=tx.QueryRow(ctx,`SELECT count(*) FROM agent_runs WHERE status='running'`).Scan(&running);e!=nil{return e}
 if e=tx.QueryRow(ctx,`SELECT count(*) FROM memories WHERE owner_workflow_id=$1 AND status='active'`,workflow).Scan(&memories);e!=nil{return e}
 if version!=2||versions!=2||commits!=2||running!=0{return fmt.Errorf("version, commit or running-state audit mismatch: %d %d %d %d",version,versions,commits,running)}
 var follow struct{Passed bool `json:"passed"`;Verified bool `json:"evidence_mapping_verified"`;Result struct{Run string `json:"run_id"`;Output string `json:"output"`} `json:"result"`}
 raw,e=os.ReadFile(filepath.Join(dir,"closure-followup-attempt-20261115_053748_10461c0b36bf1b69/report.private.json"));if e!=nil{return e};if e=json.Unmarshal(raw,&follow);e!=nil{return e}
 var final struct{Status string `json:"status"`;Version int `json:"workflow_version"`};if e=json.Unmarshal([]byte(follow.Result.Output),&final);e!=nil{return e}
 var status string;var persistedVersion int
 if e=tx.QueryRow(ctx,`SELECT status,(record->>'workflow_version')::integer FROM agent_runs WHERE run_id=$1`,follow.Result.Run).Scan(&status,&persistedVersion);e!=nil{return e}
 if !follow.Passed||!follow.Verified||final.Status!="COMPLETED"||final.Version!=version||status!="succeeded"||persistedVersion!=version{return fmt.Errorf("followup final and persisted run mismatch")}
 report["active_version"]=version;report["historical_versions"]=versions;report["committed_sessions"]=commits;report["active_memories"]=memories;report["running_runs"]=running;report["followup_run_id"]=follow.Result.Run;report["followup_verified"]=true;report["passed"]=true
 if e=tx.Commit(ctx);e!=nil{return e};raw,e=json.MarshalIndent(report,"","  ");if e!=nil{return e};if e=os.WriteFile(filepath.Join(dir,"final-readonly-audit.private.json"),raw,0600);e!=nil{return e}
 fmt.Printf("Read-only final audit passed: active v%d, %d historical versions, %d committed sessions, %d active memories, %d running runs; persisted followup verified.\n",version,versions,commits,memories,running)
 return nil
}
