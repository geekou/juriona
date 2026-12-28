package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"juriona/internal/config"
	"juriona/internal/security"
)

// Only use a disposable PostgreSQL database. Each test gets its own schema,
// migration history, storage directories and application users.
func testAPI(t *testing.T) *API {
	t.Helper()
	dsn := os.Getenv("JURIONA_TEST_DATABASE_URL")
	if dsn == "" { t.Skip("set JURIONA_TEST_DATABASE_URL to run PostgreSQL integration tests") }
	ctx := context.Background()
	base,err:=pgxpool.New(ctx,dsn)
	if err!=nil { t.Fatal(err) }
	t.Cleanup(base.Close)
	schema:="test_"+strings.ReplaceAll(uuid.NewString(),"-","")
	if _,err=base.Exec(ctx,"CREATE SCHEMA "+schema);err!=nil { t.Fatal(err) }
	t.Cleanup(func(){if _,err:=base.Exec(ctx,"DROP SCHEMA "+schema+" CASCADE");err!=nil{t.Error(err)}})
	cfg:=base.Config()
	cfg.ConnConfig.RuntimeParams["search_path"]=schema+",public"
	pool,err:=pgxpool.NewWithConfig(ctx,cfg)
	if err!=nil { t.Fatal(err) }
	t.Cleanup(pool.Close)
	db:=stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if err:=goose.SetDialect("postgres");err!=nil{t.Fatal(err)}
	if err:=goose.Up(db,"../../db/migrations");err!=nil{t.Fatal(err)}
	a:=&API{DB:pool,Logger:slog.Default(),Config:config.Config{FileStorageDir:t.TempDir(),BackupDir:t.TempDir(),MaxUploadBytes:1<<20,DeepSeekModel:"test-model",AccessTokenTTL:time.Hour,RefreshTokenTTL:time.Hour,InvitationTTL:time.Hour},Secrets:security.NewLocalSecretManager(uuid.NewString())}
	t.Cleanup(func(){if err:=a.Close();err!=nil{t.Error(err)}})
	return a
}

func testUser(t *testing.T,a *API,role string) User {
	t.Helper()
	u:=User{ID:uuid.New(),DisplayName:"测试用户",Role:"lawyer",Status:"active",IsAdmin:role=="admin"}
	u.Email=u.ID.String()+"@example.org"
	_,err:=a.DB.Exec(context.Background(),`INSERT INTO users(id,email,display_name,password_hash,role,is_admin) VALUES($1,$2,$3,'unused',$4,$5)`,u.ID,u.Email,u.DisplayName,u.Role,u.IsAdmin)
	if err!=nil {t.Fatal(err)}
	return u
}

func callAPI(t *testing.T, a *API, u User, method,path,body string, want int) map[string]any {
	t.Helper()
	r:=httptest.NewRequest(method,"/api/v1"+path,strings.NewReader(body))
	auth,err:=a.createSession(r,u)
	if err!=nil { t.Fatal(err) }
	r.Header.Set("Authorization","Bearer "+auth.AccessToken)
	r.Header.Set("Content-Type","application/json")
	w:=httptest.NewRecorder()
	a.Routes().ServeHTTP(w,r)
	if w.Code!=want { t.Fatalf("%s %s: got %d, want %d: %s",method,path,w.Code,want,w.Body.String()) }
	var data map[string]any
	if w.Body.Len()>0 && strings.Contains(w.Header().Get("Content-Type"),"json") {if err:=json.Unmarshal(w.Body.Bytes(),&data);err!=nil{t.Fatal(err)}}
	return data
}

func TestExternalJobResults(t *testing.T) {
	a:=testAPI(t)
	u:=testUser(t,a,"lawyer")
	admin:=testUser(t,a,"admin")
	ctx:=context.Background()
	for _,scenario:=range []string{"unconfigured","cancelled","interrupted","completed","disabled"} {
		t.Run(scenario,func(t *testing.T){
			session:=callAPI(t,a,u,http.MethodPost,"/ai/sessions",`{}`,201)
			run:=callAPI(t,a,u,http.MethodPost,"/ai/sessions/"+session["id"].(string)+"/runs",`{"message":"test"}`,202)
			id:=uuid.MustParse(run["runId"].(string))
			job:=uuid.MustParse(run["jobId"].(string))
			lease:=uuid.New()
			var payload []byte
			if err:=a.DB.QueryRow(ctx,`UPDATE jobs SET status='running',locked_at=now(),lease_token=$1,attempts=1 WHERE id=$2 RETURNING payload`,lease,job).Scan(&payload);err!=nil{t.Fatal(err)}
			want,code:="failed","AI_RUNTIME_ERROR"
			switch scenario {
			case "cancelled":
				code="AI_CANCELLED"
				for range 2 { callAPI(t,a,u,"POST","/ai/runs/"+id.String()+"/cancel",`{}`,200) }
			case "interrupted", "completed":
				if _,err:=a.DB.Exec(ctx,`UPDATE ai_runs SET status='running' WHERE id=$1`,id);err!=nil{t.Fatal(err)}
				code="AI_INTERRUPTED"
				if scenario=="completed" {
					want,code="completed",""
					if err:=a.completeAIRun(ctx,id,uuid.MustParse(session["id"].(string)),"result","");err!=nil{t.Fatal(err)}
				}
			case "disabled":
				code="ACCOUNT_DISABLED"
				callAPI(t,a,admin,"PATCH","/admin/users/"+u.ID.String()+"/status",`{"status":"disabled"}`,200)
			}
			a.runJob(ctx,job,lease,"ai_run",payload)
			var status,jobStatus,gotCode,event string
			var count int
			err:=a.DB.QueryRow(ctx,`SELECT r.status,j.status,coalesce(r.error_code,''),count(*),min(e.event_type) FROM ai_runs r JOIN jobs j ON j.id=$2 JOIN ai_run_events e ON e.run_id=r.id WHERE r.id=$1 AND e.event_type IN ('run.completed','run.failed') AND j.completed_at IS NOT NULL GROUP BY r.id,j.id`,id,job).Scan(&status,&jobStatus,&gotCode,&count,&event)
			if err!=nil || status!=want || jobStatus!=want || gotCode!=code || count!=1 || event!="run."+want { t.Fatalf("run=%s job=%s code=%s events=%d type=%s err=%v",status,jobStatus,gotCode,count,event,err) }
		})
	}
}
