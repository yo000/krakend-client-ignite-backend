package main

/*
 * krakend.io backend plugin to Apache Ignite 2.x
 */

// curl -i -XPOST http://localhost:8080/v1/ignite-tcp -d '{ "schema": "PUBLIC", "query": "SELECT * FROM PUBLIC.ORGANIZATION", "gettypes": true}'

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/xwb1989/sqlparser"
	_ "github.com/yo000/ignite-go-client/sql"
)

const (
	pluginName     = "krakend-client-ignite-backend"
	pluginVersion  = "0.3"
	maxQueryLength = 65536 // 64KB max query size to prevent memory exhaustion
)

var (
	gMaxIdleConn     = 3
	gMaxOpenConn     = 10
	gConnMaxLifetime = 0
	// Query timeout in milliseconds
	gMsTimeout        = 60000
	gDistributedJoins = false
)

// Connection error messages, they will initiate a reconnect when detected
var connectionErrors = []string{
	"broken pipe",
	"connection reset",
	"connection refused",
	"server closed the connection",
	"write: connection reset",
	"write: broken pipe",
	"failed to write operation",
	"failed to send request",
	"io timeout",
	"context deadline exceeded",
}

// DB pool wrapper to catch errors and reconnect
type dbWrapper struct {
	db     *sql.DB
	config map[string]interface{}
	mu     sync.RWMutex
}

// ClientRegisterer is the symbol the plugin loader will try to load. It must implement the RegisterClient interface
var ClientRegisterer = registerer(pluginName)

type registerer string

type ClientQuery struct {
	Schema   string `json:"schema"`
	Query    string `json:"query"`
	GetTypes bool   `json:"gettypes"`
}

var logger Logger = nil

type Result struct {
	Success        bool                     `json:"success"`
	Message        string                   `json:"message"`
	Count          int                      `json:"count"`
	QueryTimestamp string                   `json:"querytimestamp"`
	Response       []map[string]interface{} `json:"data"`
}

type ResultWithType struct {
	Result
	DataTypes map[string]string `json:"datatypes"`
}

func (registerer) RegisterLogger(v interface{}) {
	l, ok := v.(Logger)
	if !ok {
		return
	}
	logger = l
	logger.Debug(fmt.Sprintf("[PLUGIN: %s] Logger loaded", ClientRegisterer))
}

func (r registerer) RegisterClients(f func(name string, handler func(context.Context, map[string]interface{}) (http.Handler, error))) {
	f(string(r), r.registerClients)
}

// DB Wrapper functions
func (w *dbWrapper) isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := strings.ToLower(err.Error())
	for _, ce := range connectionErrors {
		if strings.Contains(errMsg, ce) {
			return true
		}
	}
	return false
}

func (w *dbWrapper) QueryContext(ctx context.Context, query string) (*sql.Rows, error) {
	w.mu.RLock()
	db := w.db
	w.mu.RUnlock()

	rows, err := db.QueryContext(ctx, query)
	if err != nil && w.isConnectionError(err) {
		logger.Warning(fmt.Sprintf("%s: Connection error detected, attempting reconnect: %v", pluginName, err))
		if reconnectErr := w.reconnect(ctx); reconnectErr == nil {
			logger.Info(fmt.Sprintf("%s: Reconnection successful, retrying query", pluginName))
			w.mu.RLock()
			db = w.db
			w.mu.RUnlock()
			return db.QueryContext(ctx, query)
		} else {
			logger.Error(fmt.Sprintf("%s: Reconnection failed: %v", pluginName, reconnectErr))
		}
	}
	return rows, err
}

func (w *dbWrapper) reconnect(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.db != nil {
		w.db.Close()
	}

	newDB, err := openDatabase(w.config, ctx)
	if err != nil {
		return fmt.Errorf("failed to reopen connection: %v", err)
	}
	w.db = newDB
	return nil
}

func newDbWrapper(config map[string]interface{}, ctx context.Context) (*dbWrapper, error) {
	db, err := openDatabase(config, ctx)
	if err != nil {
		return nil, err
	}
	return &dbWrapper{
		db:     db,
		config: config,
	}, nil
}

// Utils
func getMaxIdleConn(config map[string]interface{}) int {
	m, ok := config["max-idle-conn"]
	if !ok {
		return gMaxIdleConn
	}
	switch m.(type) {
	case float64:
		return int(m.(float64))
	case int:
		return m.(int)
	case int64:
		return int(m.(int64))
	default:
		logger.Error(fmt.Sprintf("max-idle-conn is an unknown type: %T; setting default", m))
	}
	return gMaxIdleConn
}

func getMaxOpenConn(config map[string]interface{}) int {
	m, ok := config["max-open-conn"]
	if !ok {
		return gMaxOpenConn
	}
	switch m.(type) {
	case float64:
		return int(m.(float64))
	case int:
		return m.(int)
	case int64:
		return int(m.(int64))
	default:
		logger.Error(fmt.Sprintf("max-open-conn is an unknown type: %T; setting default", m))
	}
	return gMaxOpenConn
}

func getMaxConnLifetime(config map[string]interface{}) int {
	m, ok := config["conn-max-lifetime"]
	if !ok {
		return gConnMaxLifetime
	}
	switch m.(type) {
	case float64:
		return int(m.(float64))
	case int:
		return m.(int)
	case int64:
		return int(m.(int64))
	default:
		logger.Error(fmt.Sprintf("conn-max-lifetime is an unknown type: %T; setting default", m))
	}
	return gConnMaxLifetime
}

func getTimeout(config map[string]interface{}) int {
	m, ok := config["timeout"]
	if !ok {
		return gMsTimeout
	}
	switch m.(type) {
	case float64:
		return int(m.(float64))
	case int:
		return m.(int)
	case int64:
		return int(m.(int64))
	default:
		logger.Error(fmt.Sprintf("timeout is an unknown type: %T; setting default", m))
	}
	return gMsTimeout
}

func getDistributedJoins(config map[string]interface{}) bool {
	m, ok := config["distributed-joins"]
	if !ok {
		return gDistributedJoins
	}
	switch m.(type) {
	case bool:
		return bool(m.(bool))
	case float64:
		return int(m.(float64)) != 0
	case int:
		return m.(int) != 0
	case int64:
		return m.(int64) != 0
	default:
		logger.Error(fmt.Sprintf("distributed-joins is an unknown type: %T; setting default", m))
	}
	return gDistributedJoins
}

func (r registerer) registerClients(registerCtx context.Context, extra map[string]interface{}) (http.Handler, error) {
	// check the passed configuration and initialize the plugin
	name, ok := extra["name"].(string)
	if !ok {
		return nil, errors.New("wrong config")
	}
	if name != string(r) {
		return nil, fmt.Errorf("unknown register %s", name)
	}

	// check the cfg. If the modifier requires some configuration,
	// it should be under the name of the plugin. E.g.:
	/*
		"extra_config":{
			"plugin/http-client":{
				"name":"krakend-client-ignite-backend",
				"krakend-client-ignite-backend":{
					"server": "ignite.mine.lan",
					"port": 10800,
					"username": "krakend",
					"password": "password",
					"@comment": "Queries are not limited to this table, but it should exist. timeout is in milliseconds.",
					"table": "SQL_PUBLIC_ORGANIZATION",
					"tls": "no",
					"tls-insecure": "no",
					"max-idle-conn": 3,
					"max-open-conn": 10,
					"conn-max-lifetime": 0,
					"timeout": 60000
				}
			}
		}
	*/

	// The config variable contains all the keys you have defined in the configuration:
	config, ok := extra[pluginName].(map[string]interface{})
	if !ok || config == nil {
		return nil, fmt.Errorf("missing or invalid %s configuration", pluginName)
	}

	logger.Info(fmt.Sprintf("%s: version %s, Initializing connection to ignite", pluginName, pluginVersion))
	// Initialize ignite connection pool
	ctx, _ := context.WithTimeout(context.Background(), 5*time.Second)
	wrapper, err := newDbWrapper(config, ctx)
	if err != nil {
		logger.Error(fmt.Sprintf("%s: Error initializing ignite connection : %s", pluginName, err.Error()))
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			http.Error(w, "Backend is not ready", http.StatusInternalServerError)
			return
		}), err
	}
	// FIXME: Where to do this ?
	//defer db.Close()
	wrapper.db.SetConnMaxLifetime(time.Duration(getMaxConnLifetime(config)))
	wrapper.db.SetMaxIdleConns(getMaxIdleConn(config))
	wrapper.db.SetMaxOpenConns(getMaxOpenConn(config))
	gDistributedJoins = getDistributedJoins(config)

	logger.Info(fmt.Sprintf("%s: Ignite MaxConnLifetime set to %ds", pluginName, getMaxConnLifetime(config)))
	logger.Info(fmt.Sprintf("%s: Ignite MaxIdleConn set to %d", pluginName, getMaxIdleConn(config)))
	logger.Info(fmt.Sprintf("%s: Ignite MaxOpenConn set to %d", pluginName, getMaxOpenConn(config)))
	logger.Info(fmt.Sprintf("%s: Ignite query timeout set to %dms", pluginName, gMsTimeout))
	logger.Info(fmt.Sprintf("%s: Ignite distributed-joins set to %t", pluginName, getDistributedJoins(config)))
	logger.Info(fmt.Sprintf("%s: Ignite connection initialized successfully", pluginName))

	// return the actual handler wrapping or your custom logic so it can be used as a replacement for the default http handler
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// Timestamp is a way to trace this query
		ts := time.Now()
		tss := ts.Format(time.RFC3339Nano)
		if strings.EqualFold(req.Method, "POST") {
			decoder := json.NewDecoder(req.Body)

			var q ClientQuery
			err := decoder.Decode(&q)
			if err != nil {
				propagateError(w, "", http.StatusNotAcceptable, err, tss)
				return
			}

			// Should I ?
			_ = req.Body.Close()

			//logger.Debug("Post OK, body was read: ", fmt.Sprintf("%v", q))

			// Check query size to prevent memory exhaustion
			if len(q.Query) > maxQueryLength {
				err := fmt.Errorf("query too large: %d bytes (max: %d)", len(q.Query), maxQueryLength)
				propagateError(w, "", http.StatusInternalServerError, err, tss)
				return
			}

			decodedQuery, err := url.QueryUnescape(q.Query)
			if err != nil {
				decodedQuery = q.Query // fallback en cas d'erreur
			}

			// Validate query
			stmt, err := validateQuery(decodedQuery)
			if err != nil {
				propagateError(w, decodedQuery, http.StatusInternalServerError, err, tss)
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			// Use ExecContext for mutations (INSERT/UPDATE/DELETE), QueryContext for SELECT
			var b []byte
			switch stmt.(type) {
			case *sqlparser.Select:
				res, err := ExecuteQueryWithType(wrapper, ctx, decodedQuery, tss)
				if err != nil {
					propagateError(w, decodedQuery, http.StatusInternalServerError, err, tss)
					return
				}
				if q.GetTypes {
					b, err = json.Marshal(res)
				} else {
					b, err = json.Marshal(res.Result)
				}
				if err != nil {
					propagateError(w, decodedQuery, http.StatusInternalServerError, fmt.Errorf("failed to marshal response: %v", err), tss)
					return
				}
			default:
				res, err := ExecuteMutation(wrapper, ctx, decodedQuery, tss)
				if err != nil {
					propagateError(w, decodedQuery, http.StatusInternalServerError, err, tss)
					return
				}
				b, err = json.Marshal(res)
				if err != nil {
					propagateError(w, decodedQuery, http.StatusInternalServerError, fmt.Errorf("failed to marshal response: %v", err), tss)
					return
				}
			}

			w.Header().Add("Content-Type", "application/json")
			if _, err := w.Write(b); err != nil {
				logger.Error(fmt.Sprintf("%s: failed to write response: %v", pluginName, err))
			}
			logger.Info(fmt.Sprintf("%s: request: \"%s\" at %s", pluginName, decodedQuery, tss))
			return
		} else {
			// We should never land here as krakend have a "method" property which shoud be set on POST
			http.Error(w, "Only POST method is supported", http.StatusInternalServerError)
			return
		}
	}), nil
}

// Send error to client
func propagateError(w http.ResponseWriter, query string, errCode int, err error, ts string) {
	finalRes := Result{Success: false, Message: err.Error(), Count: 0, Response: nil, QueryTimestamp: ts}
	w.Header().Add("Content-Type", "application/json")
	b, _ := json.Marshal(finalRes)
	w.Write(b)
	http.Error(w, err.Error(), http.StatusInternalServerError)
	w.WriteHeader(errCode)
	logger.Error(fmt.Sprintf("%s: Request: \"%s\" at %s: %s", pluginName, query, ts, err.Error()))
}

func checkIgniteArgs(config map[string]interface{}) error {
	if _, ok := config["server"]; ok != true {
		return fmt.Errorf("server not found in %s config", pluginName)
	}
	p, ok := config["port"]
	if !ok {
		return fmt.Errorf("port not found in %s config", pluginName)
	}
	switch p.(type) {
	case float64:
		po := int(p.(float64))
		delete(config, "port")
		config["port"] = po
	case int:
	case int64:
	default:
		return fmt.Errorf("port is an unknown type: %T", p)
	}
	if _, ok := config["username"]; ok != true {
		return fmt.Errorf("username not found in %s config", pluginName)
	}
	if _, ok := config["password"]; ok != true {
		return fmt.Errorf("password not found in %s config", pluginName)
	}
	if _, ok := config["table"]; ok != true {
		return fmt.Errorf("table not found in %s config", pluginName)
	}
	t, ok := config["tls"]
	if ok != true {
		return fmt.Errorf("tls not found in %s config", pluginName)
	}
	if !strings.EqualFold(t.(string), "yes") && !strings.EqualFold(t.(string), "no") {
		return fmt.Errorf("tls should be \"yes\" or \"no\"")
	}
	ti, ok := config["tls-insecure"]
	if ok != true {
		return fmt.Errorf("tls-insecure not found in %s config", pluginName)
	}
	if !strings.EqualFold(ti.(string), "yes") && !strings.EqualFold(ti.(string), "no") {
		return fmt.Errorf("tls-insecure should be \"yes\" or \"no\"")
	}

	return nil
}

func removeSqlParserPrefix(errorMsg string) string {
	return strings.Replace(errorMsg, "*sqlparser.", "", 1)
}

// Test if query is valid, and a supported type (SELECT, INSERT, UPDATE, DELETE)
func validateQuery(query string) (sqlparser.Statement, error) {
	stmt, err := sqlparser.Parse(query)
	if err != nil {
		return nil, fmt.Errorf("Invalid query : %v\n", err)
	}

	switch stmt.(type) {
	case *sqlparser.Select, *sqlparser.Insert, *sqlparser.Update, *sqlparser.Delete:
		return stmt, nil
	case *sqlparser.DDL:
		return nil, fmt.Errorf(removeSqlParserPrefix(fmt.Sprintf("Unsupported SQL statement : %T", stmt)))
	default:
		return nil, fmt.Errorf(removeSqlParserPrefix(fmt.Sprintf("Unknown SQL statement : %T", stmt)))
	}
}

func openDatabase(config map[string]interface{}, ctx context.Context) (*sql.DB, error) {
	if err := checkIgniteArgs(config); err != nil {
		return nil, err
	}
	gMsTimeout = getTimeout(config)
	// Does not seem to affect queries
	pagesize := 10000
	dj := "no"
	if gDistributedJoins {
		dj = "yes"
	}
	url := fmt.Sprintf("tcp://%s:%d/%s?version=1.1.0&username=%s&password=%s&tls=%s&tls-insecure-skip-verify=%s&page-size=%d&timeout=%d&distributed-joins=%s", config["server"], config["port"], config["table"], config["username"], config["password"], config["tls"], config["tls-insecure"], pagesize, gMsTimeout, dj)
	// Danger : password will be in logs
	//logger.Debug(fmt.Sprintf("%s: url = %s", pluginName, url))
	db, err := sql.Open("ignite", url)
	if err != nil {
		return db, fmt.Errorf("failed to open connection: %v", err)
	}

	// ping
	if err = db.PingContext(ctx); err != nil {
		return db, fmt.Errorf("ping failed: %v", err)
	}
	return db, nil
}

func ExecuteQueryWithType(wrapper *dbWrapper, ctx context.Context, query string, ts string) (ResultWithType, error) {
	var finalRes ResultWithType

	rows, err := wrapper.QueryContext(ctx, query)
	if err != nil {
		return finalRes, fmt.Errorf("failed sql query %s: %v", query, err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			logger.Error(fmt.Sprintf("%s: error closing rows: %v", pluginName, err))
		}
	}()

	columns, err := rows.Columns()
	if err != nil {
		return finalRes, fmt.Errorf("failed to get columns: %v", err)
	}
	colCount := len(columns)
	values := make([]interface{}, colCount)
	// Pointer array to give to Rows.Scan, values will be saved into values array
	valuePtrs := make([]interface{}, colCount)
	var results []map[string]interface{}
	finalRes.DataTypes = make(map[string]string)

	// Get column types before iteration (only needed once for schema info)
	if colCount > 0 {
		ct, err := rows.ColumnTypes()
		if err != nil {
			logger.Warning(fmt.Sprintf("%s: failed to get column types: %v", pluginName, err))
		} else {
			for _, c := range ct {
				finalRes.DataTypes[c.Name()] = c.DatabaseTypeName()
			}
		}
	}

	for rows.Next() {
		result := make(map[string]interface{})
		// initialize our pointers
		for i := range columns {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return finalRes, fmt.Errorf("failed to get row: %v", err)
		}

		for i, col := range columns {
			val := values[i]
			b, ok := val.([]byte)
			var v interface{}
			if ok {
				v = string(b)
			} else {
				v = val
			}
			result[col] = v
		}
		results = append(results, result)
	}

	// Check for errors during iteration
	if err := rows.Err(); err != nil {
		return finalRes, fmt.Errorf("error iterating rows: %v", err)
	}

	finalRes.Success = true
	finalRes.Count = len(results)
	finalRes.Message = ""
	finalRes.Response = results
	finalRes.QueryTimestamp = ts

	return finalRes, nil
}

// ExecuteMutation executes INSERT/UPDATE/DELETE statements using ExecContext
// Note: Mutations do NOT reconnect on connection errors - they fail immediately
func ExecuteMutation(wrapper *dbWrapper, ctx context.Context, query string, ts string) (Result, error) {
	wrapper.mu.RLock()
	db := wrapper.db
	wrapper.mu.RUnlock()

	result, err := db.ExecContext(ctx, query)
	if err != nil {
		return Result{}, fmt.Errorf("failed to execute mutation %s: %v", query, err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return Result{}, fmt.Errorf("failed to get rows affected: %v", err)
	}

	return Result{
		Success:        true,
		Message:        "",
		Count:          int(rowsAffected),
		QueryTimestamp: ts,
		Response:       []map[string]interface{}{{"rows_affected": rowsAffected}},
	}, nil
}

func main() {}

type Logger interface {
	Debug(v ...interface{})
	Info(v ...interface{})
	Warning(v ...interface{})
	Error(v ...interface{})
	Critical(v ...interface{})
	Fatal(v ...interface{})
}
