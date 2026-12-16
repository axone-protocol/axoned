Feature: Logic Ask rejects invalid source and exhausted budgets
  A request-level error must not be returned as an ordinary Prolog result or leave a partial answer.

  Scenario: Reject an invalid token in the program before running the query
    Given the program:
      """ prolog
      father°(bob, alice).
      """
    And the query:
      """ prolog
      father(bob, X).
      """
    When the query is attempted
    Then the query is rejected with invalid argument: "error compiling query: unexpected token: invalid(°)"

  Scenario: Reject an invalid token in the query
    Given the query:
      """ prolog
      father°(bob, X).
      """
    When the query is attempted
    Then the query is rejected with invalid argument: "error executing query: unexpected token: invalid(°)"

  Scenario: Reject an unterminated quoted string in the query
    Given the query:
      """ prolog
      father("bob"", X).
      """
    When the query is attempted
    Then the query is rejected with invalid argument: "error executing query: EOF"

  Scenario: Reject a program that needs more variables than the interpreter can allocate
    Given the module configuration:
      """ json
      {"limits": {"max_variables": 1}}
      """
    And the program:
      """ prolog
      p(X).
      """
    And the query:
      """ prolog
      p(a).
      """
    When the query is attempted
    Then the query is rejected with limit exceeded: "maximum number of variables reached"

  Scenario: Reject a query that needs more variables while parsing
    Given the module configuration:
      """ json
      {"limits": {"max_variables": 1}}
      """
    And the query:
      """ prolog
      p(X).
      """
    When the query is attempted
    Then the query is rejected with limit exceeded: "maximum number of variables reached"

  Scenario: Reject a query that exhausts the variable budget during evaluation
    Given the module configuration:
      """ json
      {"limits": {"max_variables": 1000}}
      """
    And the query:
      """ prolog
      length(List, 100000).
      """
    When the query is attempted
    Then the query is rejected with limit exceeded: "maximum number of variables reached"

  Scenario: Do not return an earlier solution when searching for more exhausts the variable budget
    Given the module configuration:
      """ json
      {"limits": {"max_variables": 1000}}
      """
    And the program:
      """ prolog
      l(L) :- length(L, 1).
      l(L) :- length(L, 1000).
      """
    And the query:
      """ prolog
      l(L).
      """
    When the query is attempted (limited to 2 solutions)
    Then the query is rejected with limit exceeded: "maximum number of variables reached"

  Scenario: Reject term allocations during parsing when the query runs out of gas
    Given the query has a gas limit of 6000
    And the module configuration:
      """ json
      {"gas_policy": {"memory_coeff": 100000}}
      """
    And the query:
      """ prolog
      X = pair(a,b).
      """
    When the query is attempted
    Then the query is rejected with limit exceeded: "out of gas: logic <TermCell>"

  Scenario: Prolog catch cannot turn an exhausted term-cell quota into success
    Given the query:
      """ prolog
      catch(length(_, 1000001), _, true).
      """
    When the query is attempted
    Then the query is rejected with limit exceeded: "Prolog term-cell quota"
